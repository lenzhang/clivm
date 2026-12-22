using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Diagnostics;
using System.IO;
using System.IO.Pipes;
using System.Linq;
using System.Net;
using System.Net.Sockets;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Security.AccessControl;
using System.Security.Principal;
using System.ServiceProcess;
using System.Text;
using System.Text.Json;
using System.Threading;
using System.Windows.Automation;
using System.Windows.Media;
using System.Windows.Media.Imaging;
using Microsoft.Win32;

sealed class ClivmWinHelper : ServiceBase
{
    record Settings(string app_id, string executable, string[] roots);
    static readonly Settings Config = JsonSerializer.Deserialize<Settings>(
        File.ReadAllText(Path.Combine(AppContext.BaseDirectory, "guest.json")))!;
    static string Image => Path.GetFileName(Config.executable);
    static readonly string HelperVersion = typeof(ClivmWinHelper).Assembly
        .GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion ?? "dev";
    static string Local => Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData);

    [MTAThread]
    static void Main(string[] args)
    {
        if (args.Length == 1 && args[0] == "--interactive") Serve();
        else Run(new ClivmWinHelper { ServiceName = "ClivmWinHelper" });
    }

    // The LocalSystem service owns no network listener and never drives UIA.
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    struct Startup {
        public int cb;
        public string? reserved, desktop, title;
        public int x, y, width, height, cols, rows, fill, flags;
        public short show, reservedSize;
        public IntPtr reserved2, stdin, stdout, stderr;
    }
    [StructLayout(LayoutKind.Sequential)]
    struct Child { public IntPtr process, thread; public int pid, tid; }
    [DllImport("kernel32")] static extern uint WTSGetActiveConsoleSessionId();
    [DllImport("wtsapi32", SetLastError=true)] static extern bool WTSQueryUserToken(uint session, out IntPtr token);
    [DllImport("userenv", SetLastError=true)] static extern bool CreateEnvironmentBlock(out IntPtr env, IntPtr token, bool inherit);
    [DllImport("userenv")] static extern bool DestroyEnvironmentBlock(IntPtr env);
    [DllImport("kernel32")] static extern bool CloseHandle(IntPtr handle);
    [DllImport("kernel32")] static extern IntPtr OpenProcess(uint access, bool inherit, int pid);
    [DllImport("kernel32", CharSet=CharSet.Unicode)] static extern bool QueryFullProcessImageName(IntPtr process, int flags, StringBuilder name, ref int size);
    [DllImport("advapi32", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern bool CreateProcessAsUser(IntPtr token, string app, StringBuilder command,
        IntPtr processAttributes, IntPtr threadAttributes, bool inherit, uint flags,
        IntPtr environment, string directory, ref Startup start, out Child result);

    readonly object gate = new();
    Timer? timer;
    Process? worker;
    bool stopped;
    protected override void OnStart(string[] args)
    {
        KeepFineClock();
        using var key = Registry.LocalMachine.CreateSubKey(
            @"SOFTWARE\Microsoft\Windows\Windows Error Reporting\LocalDumps\" + Image);
        key.SetValue("DumpFolder", @"%LOCALAPPDATA%\CrashDumps", RegistryValueKind.ExpandString);
        key.SetValue("DumpType", 1, RegistryValueKind.DWord);
        timer = new Timer(_ => Supervise(), null, 0, 2000);
        new Thread(ServeClock) { IsBackground = true }.Start();
    }

    // The virtual display has no vertical blank, so Windows paces the desktop
    // with a timer. On its default 15.6 ms clock that timer comes late and a
    // dragged window moves 45 times per second; on a 1 ms clock 58 times. The
    // request lasts as long as the service and counts for the desktop because
    // setup.ps1 sets GlobalTimerResolutionRequests.
    [StructLayout(LayoutKind.Sequential)]
    struct PowerThrottling { public uint version, control, state; }
    [DllImport("kernel32", SetLastError=true)]
    static extern bool SetProcessInformation(IntPtr process, int kind, ref PowerThrottling info, int size);
    [DllImport("winmm")] static extern uint timeBeginPeriod(uint ms);

    static void KeepFineClock()
    {
        // ProcessPowerThrottling with IGNORE_TIMER_RESOLUTION switched off:
        // Windows may otherwise drop the request of a process without windows.
        var honour = new PowerThrottling { version = 1, control = 4 };
        SetProcessInformation(GetCurrentProcess(), 4, ref honour, Marshal.SizeOf<PowerThrottling>());
        timeBeginPeriod(1);
    }

    // Windows sets its clock from the hardware clock in whole seconds at boot,
    // so a guest runs up to a second behind the host. The host sends its time
    // to the worker, which lacks the privilege to set the clock and forwards
    // the difference here. A guest that continues from saved memory is behind
    // by the age of the snapshot, so the clock may move forward by any amount
    // up to MaxClockForwardMS, but back only by MaxClockOffsetMS.
    const string ClockPipe = "clivm-clock";
    const long MaxClockOffsetMS = 5000;
    const long MaxClockForwardMS = 10L * 366 * 24 * 3600 * 1000;
    static string? RefuseOffset(long offsetMS) =>
        offsetMS < -MaxClockOffsetMS ? $"offset {offsetMS} ms is more than {MaxClockOffsetMS} ms back" :
        offsetMS > MaxClockForwardMS ? $"offset {offsetMS} ms is more than {MaxClockForwardMS} ms forward" : null;
    [StructLayout(LayoutKind.Sequential)]
    struct Luid { public uint low; public int high; }
    [StructLayout(LayoutKind.Sequential)]
    struct TokenPrivilege { public int count; public Luid luid; public int attributes; }
    [StructLayout(LayoutKind.Sequential)]
    struct SystemTime { public short year, month, dayOfWeek, day, hour, minute, second, ms; }
    [DllImport("advapi32", SetLastError=true)]
    static extern bool OpenProcessToken(IntPtr process, int access, out IntPtr token);
    [DllImport("advapi32", SetLastError=true, CharSet=CharSet.Unicode)]
    static extern bool LookupPrivilegeValue(string? system, string name, out Luid luid);
    [DllImport("advapi32", SetLastError=true)]
    static extern bool AdjustTokenPrivileges(IntPtr token, bool disableAll, ref TokenPrivilege state,
        int length, IntPtr previous, IntPtr returned);
    [DllImport("kernel32")] static extern IntPtr GetCurrentProcess();
    [DllImport("kernel32", SetLastError=true)] static extern bool SetSystemTime(ref SystemTime time);

    void ServeClock()
    {
        var security = new PipeSecurity();
        security.AddAccessRule(new PipeAccessRule(new SecurityIdentifier(WellKnownSidType.LocalSystemSid, null),
            PipeAccessRights.FullControl, AccessControlType.Allow));
        security.AddAccessRule(new PipeAccessRule(new SecurityIdentifier(WellKnownSidType.InteractiveSid, null),
            PipeAccessRights.ReadWrite, AccessControlType.Allow));
        while (!stopped)
        {
            try {
                using var pipe = NamedPipeServerStreamAcl.Create(ClockPipe, PipeDirection.InOut, 1,
                    PipeTransmissionMode.Byte, PipeOptions.None, 64, 256, security);
                pipe.WaitForConnection();
                var offset = new byte[8];
                pipe.ReadExactly(offset);
                pipe.Write(Encoding.UTF8.GetBytes(ShiftClock(BitConverter.ToInt64(offset)) ?? "ok"));
            } catch (Exception ex) when (!stopped) {
                EventLog.WriteEntry("clock: " + ex.Message, EventLogEntryType.Warning);
                Thread.Sleep(1000);
            }
        }
    }

    static string? ShiftClock(long offsetMS)
    {
        if (RefuseOffset(offsetMS) is string refused) return refused;
        if (!OpenProcessToken(GetCurrentProcess(), 0x28, out var token)) return new Win32Exception().Message;
        try {
            var privilege = new TokenPrivilege { count = 1, attributes = 2 };
            if (!LookupPrivilegeValue(null, "SeSystemtimePrivilege", out privilege.luid) ||
                !AdjustTokenPrivileges(token, false, ref privilege, 0, IntPtr.Zero, IntPtr.Zero))
                return new Win32Exception().Message;
            if (Marshal.GetLastWin32Error() == 1300) return "SeSystemtimePrivilege not held";
        } finally { CloseHandle(token); }
        var t = DateTime.UtcNow.AddMilliseconds(offsetMS);
        var st = new SystemTime { year = (short)t.Year, month = (short)t.Month, day = (short)t.Day,
            hour = (short)t.Hour, minute = (short)t.Minute, second = (short)t.Second, ms = (short)t.Millisecond };
        return SetSystemTime(ref st) ? null : new Win32Exception().Message;
    }

    // SyncClock runs in the worker. It returns the offset that the service
    // applied, in milliseconds.
    static object SyncClock(long hostMS)
    {
        long offset = hostMS - DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();
        if (RefuseOffset(offset) is string refused) throw new InvalidDataException("set clock: " + refused);
        if (offset != 0) {
            using var pipe = new NamedPipeClientStream(".", ClockPipe, PipeDirection.InOut);
            pipe.Connect(2000);
            pipe.Write(BitConverter.GetBytes(offset));
            using var reader = new StreamReader(pipe, Encoding.UTF8);
            string status = reader.ReadToEnd();
            if (status != "ok") throw new InvalidOperationException("set clock: " + status);
        }
        return new { offset_ms = offset };
    }

    void Retire()
    {
        if (worker == null) return;
        try { if (!worker.HasExited) worker.Kill(); }
        catch (InvalidOperationException) { }
        worker.Dispose();
        worker = null;
    }

    protected override void OnStop()
    {
        lock (gate) { stopped = true; timer?.Dispose(); Retire(); }
    }

    void Supervise()
    {
        lock (gate)
        {
            if (stopped) return;
            uint session = WTSGetActiveConsoleSessionId();
            try {
                if (worker != null && !worker.HasExited && worker.SessionId == session) return;
                Retire();
                if (session == 0 || session == uint.MaxValue || !WTSQueryUserToken(session, out var token)) return;
                try {
                    if (!CreateEnvironmentBlock(out var env, token, false)) throw new Win32Exception();
                    try {
                        string exe = Environment.ProcessPath!;
                        var si = new Startup { cb = Marshal.SizeOf<Startup>(), desktop = @"winsta0\default" };
                        var cmd = new StringBuilder($"\"{exe}\" --interactive");
                        if (!CreateProcessAsUser(token, exe, cmd, IntPtr.Zero, IntPtr.Zero, false,
                            0x400, env, AppContext.BaseDirectory, ref si, out var child)) throw new Win32Exception();
                        try { worker = Process.GetProcessById(child.pid); }
                        finally { CloseHandle(child.thread); CloseHandle(child.process); }
                    } finally { DestroyEnvironmentBlock(env); }
                } finally { CloseHandle(token); }
            } catch (Exception ex) { EventLog.WriteEntry(ex.Message, EventLogEntryType.Error); }
        }
    }

    [DllImport("user32")] static extern IntPtr OpenInputDesktop(int flags, bool inherit, int access);
    [DllImport("user32", CharSet=CharSet.Unicode)]
    static extern bool GetUserObjectInformation(IntPtr h, int index, StringBuilder name, int size, out int needed);
    [DllImport("user32")] static extern bool CloseDesktop(IntPtr h);
    [DllImport("user32")] static extern IntPtr GetForegroundWindow();
    [DllImport("user32")] static extern bool SetProcessDpiAwarenessContext(IntPtr context);
    sealed class Blocked : Exception { public Blocked(string message):base(message) {} }
    static void RequireDesktop()
    {
        using var current = Process.GetCurrentProcess();
        if (current.SessionId == 0 || current.SessionId != WTSGetActiveConsoleSessionId())
            throw new Blocked("Session 0 or inactive console");
        IntPtr d = OpenInputDesktop(0, false, 1);
        if (d == IntPtr.Zero) throw new Blocked("Input desktop inaccessible (UAC or Winlogon)");
        try {
            var name = new StringBuilder(256);
            if (!GetUserObjectInformation(d, 2, name, 512, out _) ||
                !name.ToString().Equals("Default", StringComparison.OrdinalIgnoreCase))
                throw new Blocked("Secure desktop (UAC or Winlogon)");
        } finally { CloseDesktop(d); }
    }

    static void Serve()
    {
        SetProcessDpiAwarenessContext(new IntPtr(-4));
        var server = new TcpListener(IPAddress.Any, 7733);
        server.Start(8);
        while (true)
        {
            using var client = server.AcceptTcpClient();
            // QEMU user-network gateway, or a guest-local diagnostics client.
            var peer = ((IPEndPoint)client.Client.RemoteEndPoint!).Address;
            if (!IPAddress.IsLoopback(peer) && !peer.Equals(IPAddress.Parse("10.0.2.2"))) continue;
            client.ReceiveTimeout = client.SendTimeout = 5000;
            using var stream = client.GetStream();
            long id = 0;
            object response;
            try {
                using var line = new MemoryStream();
                for (;;) {
                    int c = stream.ReadByte();
                    if (c < 0 || line.Length > 1048576) throw new InvalidDataException();
                    if (c == 10) break;
                    line.WriteByte((byte)c);
                }
                using var doc = JsonDocument.Parse(line.ToArray());
                var req = doc.RootElement;
                id = req.GetProperty("id").GetInt64();
                if (Text(req, "jsonrpc") != "2.0") throw new InvalidDataException();
                object result = Dispatch(Text(req, "method"), req.GetProperty("params"));
                response = new { jsonrpc = "2.0", id, result };
            } catch (Exception ex) {
                response = new { jsonrpc = "2.0", id, error = new {
                    code = ex is Blocked ? -32001 : -32000, message = ex.Message } };
            }
            try { JsonSerializer.Serialize(stream, response, new JsonSerializerOptions {MaxDepth=128}); stream.WriteByte(10); }
            catch (IOException) { }
        }
    }

    static string Text(JsonElement e, string name) =>
        e.TryGetProperty(name, out var v) ? v.GetString() ?? "" : "";

    static Process[] Applications() => Process.GetProcessesByName(Path.GetFileNameWithoutExtension(Image))
        .Where(p => p.SessionId == WTSGetActiveConsoleSessionId() &&
            string.Equals(ImagePath(p.Id), Config.executable, StringComparison.OrdinalIgnoreCase)).ToArray();

    // Process.MainModule is null until a new process has loaded its main
    // module, so a launched app looked like it had exited, and it throws for
    // an elevated app. The kernel knows the image path from the start.
    static string? ImagePath(int pid)
    {
        IntPtr handle = OpenProcess(0x1000 /* PROCESS_QUERY_LIMITED_INFORMATION */, false, pid);
        if (handle == IntPtr.Zero) return null;
        try {
            var name = new StringBuilder(1024);
            int size = name.Capacity;
            return QueryFullProcessImageName(handle, 0, name, ref size) ? name.ToString(0, size) : null;
        } finally { CloseHandle(handle); }
    }

    static string StatePath(JsonElement p, bool read)
    {
        string root = Text(p, "path").Replace('/', '\\');
        if (!Config.roots.Any(r => r.Replace('/', '\\').Equals(root, StringComparison.OrdinalIgnoreCase)))
            throw new UnauthorizedAccessException("Unconfigured state root");
        string[] parts = root.Split('\\', 2);
        string dir = parts[0].ToUpperInvariant() switch {
            "%LOCALAPPDATA%" => Local,
            "%APPDATA%" => Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData),
            _ => throw new UnauthorizedAccessException()
        };
        string relative = parts[1] + (read ? "\\" + Text(p, "relative") : "");
        foreach (string part in relative.Split('\\', '/')) {
            if (part.Length == 0 || part.TrimEnd(' ', '.') != part || part.IndexOfAny(Path.GetInvalidFileNameChars()) >= 0)
                throw new UnauthorizedAccessException();
            dir = Path.Combine(dir, part);
            if ((File.GetAttributes(dir) & FileAttributes.ReparsePoint) != 0) throw new UnauthorizedAccessException();
        }
        return dir;
    }

    static object Dispatch(string method, JsonElement p)
    {
        if (p.ValueKind == JsonValueKind.Object && p.TryGetProperty("app_id", out var app)
            && app.GetString() != Config.app_id) throw new UnauthorizedAccessException();
        switch (method)
        {
            case "version":
                using (var self = Process.GetCurrentProcess())
                    return new { helper = HelperVersion, methods = Methods, app_id = Config.app_id,
                        executable = Config.executable, executable_exists = File.Exists(Config.executable),
                        roots = Config.roots, session = self.SessionId };
            case "root": return StatePath(p, false);
            case "read":
                using (var file = File.OpenRead(StatePath(p, true))) {
                    if (file.Length > 16 << 20) throw new InvalidDataException("State file too large");
                    var data = new byte[file.Length];
                    file.ReadExactly(data);
                    return data;
                }
            case "process":
                return new { app_id = Config.app_id, members = Applications().Select(proc =>
                    new { pid = proc.Id, name = Image, role = "main", running = !proc.HasExited, rss_bytes = proc.WorkingSet64 }).ToArray() };
            case "stop":
                foreach (var proc in Applications()) proc.Kill(true);
                return true;
            case "wer":
                string folder = Path.Combine(Local, "CrashDumps");
                if (!Directory.Exists(folder)) return Array.Empty<object>();
                return new DirectoryInfo(folder).GetFiles(Image + ".*.dmp")
                    .Select(f => new { cursor = f.LastWriteTimeUtc.Ticks, path = f.FullName, timestamp = f.LastWriteTimeUtc })
                    .Where(d => d.cursor > p.GetProperty("since").GetInt64()).OrderBy(d => d.cursor).ToArray();
        }
        RequireDesktop();
        switch (method)
        {
            case "launch":
                var started = Process.Start(new ProcessStartInfo(Config.executable) {
                    WorkingDirectory = Path.GetDirectoryName(Config.executable)!, UseShellExecute = false })!;
                // Return once the app reads input, so its window is there for
                // the next screenshot or UI query.
                try { started.WaitForInputIdle(5000); } catch (InvalidOperationException) { }
                return new { pid = started.Id };
            case "uia":
                IntPtr hwnd = GetForegroundWindow();
                if (hwnd == IntPtr.Zero) throw new Blocked("No foreground window for " + Config.app_id);
                int remaining = 2000;
                object tree;
                // The foreground window can close while UIA walks it.
                try { tree = Node(AutomationElement.FromHandle(hwnd), "", 0, ref remaining); }
                catch (Exception ex) when (ex is InvalidOperationException or ElementNotAvailableException or ArgumentException) {
                    throw new Blocked("No foreground window for " + Config.app_id);
                }
                return new { focused_window = hwnd.ToString(), nodes = new[] { tree }, truncated = remaining <= 0 };
            case "input":
                if (p.TryGetProperty("window", out var win) && win.GetString() != GetForegroundWindow().ToString())
                    throw new Blocked("Foreground changed");
                Input(p);
                return true;
            case "dxgi": return Dxgi.Capture();
            case "clock": return SyncClock(p.GetProperty("unix_ms").GetInt64());
            case "probe":
                // Two fixed colors prove that the captured pixel changes with the marker.
                string? first = Canary(Magenta), second = first == null ? Canary(Cyan) : null;
                return new { unix_ms = DateTimeOffset.UtcNow.ToUnixTimeMilliseconds(),
                    graphics_ok = first == null && second == null, graphics_detail = first ?? second };
            default: throw new InvalidDataException("Unknown method");
        }
    }

    static readonly string[] Methods =
        { "version", "root", "read", "process", "stop", "wer", "launch", "uia", "input", "dxgi", "probe", "clock" };

    // A 24-pixel nonactivating guest-only marker tests actual pixel changes
    // on an otherwise static desktop. Its own window class fills it with an
    // exact COLORREF: system colors and STATIC control styles vary by theme
    // and Windows build (SS_BLACKRECT draws 105,105,105 on some Windows 11).
    const uint Magenta = 0x00FF00FF, Cyan = 0x00FFFF00;
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    struct WindowClass {
        public int size;
        public uint style;
        public IntPtr proc;
        public int classExtra, windowExtra;
        public IntPtr instance, icon, cursor, background;
        public string? menu, name;
        public IntPtr smallIcon;
    }
    [DllImport("user32", CharSet=CharSet.Unicode, SetLastError=true)] static extern ushort RegisterClassEx(ref WindowClass c);
    [DllImport("gdi32")] static extern IntPtr CreateSolidBrush(uint color);
    [DllImport("kernel32", CharSet=CharSet.Unicode)] static extern IntPtr GetModuleHandle(string? name);
    [DllImport("kernel32", CharSet=CharSet.Ansi)] static extern IntPtr GetProcAddress(IntPtr module, string name);
    [DllImport("user32", CharSet=CharSet.Unicode, SetLastError=true)]
    static extern IntPtr CreateWindowEx(uint ex, string cls, string title, uint style, int x, int y,
        int w, int h, IntPtr parent, IntPtr menu, IntPtr instance, IntPtr data);
    [DllImport("user32")] static extern bool UpdateWindow(IntPtr h);
    [DllImport("user32")] static extern bool ShowWindow(IntPtr h, int command);
    [DllImport("user32")] static extern bool DestroyWindow(IntPtr h);
    [DllImport("dwmapi")] static extern int DwmFlush();
    [DllImport("dwmapi")] static extern int DwmSetWindowAttribute(IntPtr h, int attribute, ref int value, int size);
    static readonly Dictionary<uint, string> CanaryClasses = new();
    static string CanaryClass(uint color)
    {
        lock (CanaryClasses) {
            if (CanaryClasses.TryGetValue(color, out var name)) return name;
            name = "ClivmCanary" + color.ToString("X6");
            // DefWindowProc erases WM_PAINT with the class brush. No managed callback.
            var wc = new WindowClass { size = Marshal.SizeOf<WindowClass>(), name = name,
                proc = GetProcAddress(GetModuleHandle("user32.dll"), "DefWindowProcW"),
                instance = GetModuleHandle(null), background = CreateSolidBrush(color) };
            if (wc.proc == IntPtr.Zero || wc.background == IntPtr.Zero || RegisterClassEx(ref wc) == 0)
                throw new Win32Exception();
            CanaryClasses[color] = name;
            return name;
        }
    }

    // Returns null when the sampled pixel matches, otherwise what was seen.
    static string? Canary(uint color)
    {
        RequireDesktop();
        // WS_EX_NOACTIVATE | WS_EX_TOOLWINDOW | WS_EX_TOPMOST, WS_POPUP
        var h = CreateWindowEx(0x08000088, CanaryClass(color), "", 0x80000000, 8, 8, 24, 24,
            IntPtr.Zero, IntPtr.Zero, GetModuleHandle(null), IntPtr.Zero);
        if (h == IntPtr.Zero) throw new Win32Exception();
        try {
            // Windows 11 fades new windows in. The first composed frame showed
            // the marker at about 55% opacity, so turn the transition off.
            int disabled = 1;
            DwmSetWindowAttribute(h, 3 /* DWMWA_TRANSITIONS_FORCEDISABLED */, ref disabled, sizeof(int));
            ShowWindow(h, 4 /* SW_SHOWNOACTIVATE */);
            UpdateWindow(h);
            int r = (int)(color & 0xFF), g = (int)(color >> 8 & 0xFF), b = (int)(color >> 16 & 0xFF);
            string? seen = null;
            // Allow a few frames for composition in case a transition still runs.
            for (var deadline = Environment.TickCount64 + 1000; ;) {
                Marshal.ThrowExceptionForHR(DwmFlush());
                byte[] pixel = Dxgi.Capture(true);
                // Allow small changes from color management or scaling filters.
                if (Math.Abs(pixel[2] - r) <= 8 && Math.Abs(pixel[1] - g) <= 8 && Math.Abs(pixel[0] - b) <= 8) return null;
                seen = $"expected ({r},{g},{b}) at (20,20), captured ({pixel[2]},{pixel[1]},{pixel[0]})";
                if (Environment.TickCount64 > deadline) return seen;
                Thread.Sleep(50);
            }
        } finally { DestroyWindow(h); }
    }

    static object Node(AutomationElement e, string parent, int depth, ref int remaining)
    {
        remaining--;
        var c = e.Current;
        var rect = c.BoundingRectangle;
        var bounds = rect.IsEmpty ? default(System.Windows.Rect) : rect;
        string role = c.ControlType.ProgrammaticName.Replace("ControlType.", "");
        string label = c.Name, test = c.AutomationId;
        var children = new List<object>();
        if (depth < 36 && remaining > 0) {
            var walker = TreeWalker.ControlViewWalker;
            for (var child = walker.GetFirstChild(e); child != null && remaining > 0; child = walker.GetNextSibling(child))
                children.Add(Node(child, test.Length > 0 ? test : label, depth + 1, ref remaining));
        }
        return new { role, name = label, test_id = test, parent_item = parent,
            bounds = new { x=(int)bounds.X, y=(int)bounds.Y, w=(int)bounds.Width, h=(int)bounds.Height },
            enabled = c.IsEnabled, focused = c.HasKeyboardFocus,
            interactive = c.IsKeyboardFocusable || e.TryGetCurrentPattern(InvokePattern.Pattern, out _)
                || e.TryGetCurrentPattern(SelectionItemPattern.Pattern, out _), children };
    }

    // INPUT is 40 bytes on ARM64. MOUSEINPUT and KEYBDINPUT share the union.
    [StructLayout(LayoutKind.Explicit, Size=40)]
    struct HID {
        [FieldOffset(0)] public uint type;
        [FieldOffset(8)] public int x;
        [FieldOffset(12)] public int y;
        [FieldOffset(16)] public int data;
        [FieldOffset(20)] public uint mouse;
        [FieldOffset(8)] public ushort vk;
        [FieldOffset(10)] public ushort scan;
        [FieldOffset(12)] public uint keyboard;
    }
    [DllImport("user32", SetLastError=true)] static extern uint SendInput(uint count, HID[] events, int size);
    [DllImport("user32")] static extern int GetSystemMetrics(int index);

    static void Send(params HID[] events)
    {
        RequireDesktop();
        if (SendInput((uint)events.Length, events, Marshal.SizeOf<HID>()) != events.Length)
            throw new Win32Exception();
    }
    static int Number(JsonElement e, string key) => e.TryGetProperty(key, out var n) ? n.GetInt32() : 0;
    static HID Move(int x, int y)
    {
        int width = GetSystemMetrics(0), height = GetSystemMetrics(1);
        if (x < 0 || y < 0 || x >= width || y >= height) throw new ArgumentOutOfRangeException();
        return new HID { mouse=0x8001, x=x*65535/(width-1), y=y*65535/(height-1) };
    }
    static void Input(JsonElement p)
    {
        bool action = p.TryGetProperty("action", out var ev);
        if (!action) ev = p.GetProperty("remote");
        var point = ev.TryGetProperty("from", out var from) ? from : ev;
        int x = Number(point,"x"), y = Number(point,"y");
        void Click() => Send(Move(x,y), new HID {mouse=2}, new HID {mouse=4});
        switch (Text(ev, "kind"))
        {
            case "tap": Click(); break;
            case "pointer_move": Send(Move(x,y)); break;
            case "pointer_down": Send(Move(x,y), new HID {mouse=2}); break;
            case "pointer_up": Send(Move(x,y), new HID {mouse=4}); break;
            case "wheel": {
                int dx = Number(ev, "delta_x"), dy = Number(ev, "delta_y");
                if (dx == 0 && dy == 0) { Send(Move(x,y), new HID {mouse=0x800, data=0}); break; }
                var events = new List<HID> { Move(x,y) };
                if (dy != 0) events.Add(new HID {mouse=0x800, data=dy});
                if (dx != 0) events.Add(new HID {mouse=0x1000, data=dx});
                Send(events.ToArray());
                break;
            }
            case "swipe":
                var to = ev.GetProperty("to");
                int tx=Number(to,"x"), ty=Number(to,"y");
                Move(tx,ty);
                Send(Move(x,y), new HID {mouse=2});
                try {
                    for (int i=1;i<=16;i++) {
                        Thread.Sleep(12);
                        Send(Move(x+(tx-x)*i/16, y+(ty-y)*i/16));
                    }
                } finally { Send(new HID {mouse=4}); }
                break;
            case "type": case "text":
                if (action && from.ValueKind == JsonValueKind.Object) Click();
                foreach (char ch in Text(ev, "text"))
                    Send(new HID {type=1,scan=ch,keyboard=4}, new HID {type=1,scan=ch,keyboard=6});
                break;
            case "key":
                string key = Text(ev,"key").ToUpperInvariant();
                ushort vk = key switch {
                    "ENTER" => 13, "TAB" => 9, "BACKSPACE" => 8, "ESC" or "ESCAPE" => 27,
                    "LEFT" => 37, "UP" => 38, "RIGHT" => 39, "DOWN" => 40, "SPACE" => 32,
                    _ when key.Length == 1 && char.IsAsciiLetterOrDigit(key[0]) => key[0],
                    _ => throw new InvalidDataException("Unsupported key")
                };
                Send(new HID {type=1,vk=vk},new HID {type=1,vk=vk,keyboard=2});
                break;
            default: throw new InvalidDataException("Unsupported input");
        }
    }
}

// Native COM calls use the Windows SDK interface vtable order on ARM64.
// Output 0, BGRA8. Each call owns and releases its frame and staging surface.
static unsafe class Dxgi
{
    [DllImport("d3d11")]
    static extern int D3D11CreateDevice(nint adapter, int driver, nint software, uint flags,
        nint levels, uint count, uint sdk, out nint device, out int level, out nint context);
    struct TextureDesc {
        public uint width, height, mips, array, format, samples, quality, usage, bind, cpu, misc;
    }
    struct Mapped { public nint data; public uint pitch, depth; }
    static nint Slot(nint obj, int i) => (*(nint**)obj)[i];
    static void Check(int hr) => Marshal.ThrowExceptionForHR(hr);

    public static byte[] Capture(bool sample = false)
    {
        var objects = new Stack<nint>();
        nint Own(nint ptr) { objects.Push(ptr); return ptr; }
        nint Query(nint ptr, string iid)
        {
            var id = new Guid(iid);
            Check(Marshal.QueryInterface(ptr, ref id, out var result));
            return Own(result);
        }
        nint dup = 0, context = 0, stage = 0;
        bool acquired = false, mapped = false;
        try {
            Check(D3D11CreateDevice(0, 1, 0, 0x20, 0, 0, 7, out var device, out _, out context));
            Own(device); Own(context);
            var dx = Query(device, "54ec77fa-1377-44e6-8c32-88fd5f44c84c"); // IDXGIDevice
            nint adapter, output;
            Check(((delegate* unmanaged[Stdcall]<nint,nint*,int>)Slot(dx,7))(dx,&adapter));
            Own(adapter);
            Check(((delegate* unmanaged[Stdcall]<nint,uint,nint*,int>)Slot(adapter,7))(adapter,0,&output));
            Own(output);
            var output1 = Query(output, "00cddea8-939b-4b83-a340-a685226666cc");
            Check(((delegate* unmanaged[Stdcall]<nint,nint,nint*,int>)Slot(output1,22))(output1,device,&dup));
            Own(dup);
            // DXGI_OUTDUPL_FRAME_INFO starts with LastPresentTime. A frame
            // with zero there carries only a pointer update, and its texture
            // is black. That happened after typing changed the cursor shape.
            byte* info = stackalloc byte[64];
            nint resource;
            for (var deadline = Environment.TickCount64 + 1500; ;) {
                uint wait = (uint)Math.Max(0, deadline - Environment.TickCount64);
                Check(((delegate* unmanaged[Stdcall]<nint,uint,byte*,nint*,int>)Slot(dup,8))(dup,wait,info,&resource));
                if (*(long*)info != 0) break;
                Marshal.Release(resource);
                ((delegate* unmanaged[Stdcall]<nint,int>)Slot(dup,14))(dup);
                if (Environment.TickCount64 >= deadline) throw new System.TimeoutException("DXGI delivered only pointer updates");
            }
            acquired = true;
            Own(resource);
            var source = Query(resource, "6f15aaf2-d208-4e89-9ab4-489535d34f9c"); // ID3D11Texture2D
            TextureDesc desc = default;
            ((delegate* unmanaged[Stdcall]<nint,TextureDesc*,void>)Slot(source,10))(source,&desc);
            desc.usage = 3; desc.cpu = 0x20000; desc.bind = desc.misc = 0;
            Check(((delegate* unmanaged[Stdcall]<nint,TextureDesc*,nint,nint*,int>)Slot(device,5))(device,&desc,0,&stage));
            Own(stage);
            ((delegate* unmanaged[Stdcall]<nint,nint,nint,void>)Slot(context,47))(context,stage,source);
            Mapped pixels = default;
            Check(((delegate* unmanaged[Stdcall]<nint,nint,uint,int,uint,Mapped*,int>)Slot(context,14))(context,stage,0,1,0,&pixels));
            mapped = true;
            if (sample) {
                if (desc.width <= 20 || desc.height <= 20) throw new InvalidDataException();
                byte* at = (byte*)pixels.data + pixels.pitch * 20 + 20 * 4;
                return new byte[] {at[0],at[1],at[2]};
            }
            var bitmap = BitmapSource.Create((int)desc.width, (int)desc.height, 96, 96,
                PixelFormats.Bgr32, null, pixels.data, checked((int)(pixels.pitch*desc.height)), (int)pixels.pitch);
            var encoder = new PngBitmapEncoder();
            encoder.Frames.Add(BitmapFrame.Create(bitmap));
            using var data = new MemoryStream();
            encoder.Save(data);
            return data.ToArray();
        } finally {
            if (mapped) ((delegate* unmanaged[Stdcall]<nint,nint,uint,void>)Slot(context,15))(context,stage,0);
            if (acquired) ((delegate* unmanaged[Stdcall]<nint,int>)Slot(dup,14))(dup);
            foreach (var ptr in objects) Marshal.Release(ptr);
        }
    }
}
