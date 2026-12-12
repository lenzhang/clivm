package com.clivm.fastui;

import android.accessibilityservice.AccessibilityServiceInfo;
import android.app.UiAutomation;
import android.content.Context;
import android.graphics.Rect;
import android.os.Build;
import android.os.HandlerThread;
import android.os.Looper;
import android.os.SystemClock;
import android.system.ErrnoException;
import android.system.Os;
import android.util.Xml;
import android.view.InputDevice;
import android.view.MotionEvent;
import android.view.accessibility.AccessibilityNodeInfo;
import android.view.accessibility.AccessibilityWindowInfo;

import org.xmlpull.v1.XmlSerializer;

import java.io.BufferedInputStream;
import java.io.BufferedOutputStream;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.StandardCopyOption;
import java.util.List;
import java.util.UUID;
import java.util.concurrent.ArrayBlockingQueue;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.ThreadPoolExecutor;
import java.util.concurrent.TimeUnit;

@SuppressWarnings("deprecation")
public final class Server {
    private final UiAutomation ui;
    private final String key = UUID.randomUUID().toString();
    private boolean connected;
    private boolean configured;

    private static UiAutomation createAutomation(Looper looper) throws ReflectiveOperationException {
        Object connection = Class.forName("android.app.UiAutomationConnection")
                .getConstructor().newInstance();
        Class<?> connectionType = Class.forName("android.app.IUiAutomationConnection");
        try {
            return UiAutomation.class.getConstructor(Looper.class, connectionType)
                    .newInstance(looper, connection);
        } catch (NoSuchMethodException e) {
            // Some builds may omit the deprecated Looper constructor.
            Class<?> activityThread = Class.forName("android.app.ActivityThread");
            Object thread = activityThread.getMethod("systemMain").invoke(null);
            Object context = activityThread.getMethod("getSystemContext").invoke(thread);
            return UiAutomation.class.getConstructor(Context.class, connectionType)
                    .newInstance(context, connection);
        }
    }

    private Server(Looper looper) throws ReflectiveOperationException {
        ui = createAutomation(looper);
        // Only dump() and tap() should claim Android's single UiAutomation
        // session. A failed launch or health probe must leave uiautomator usable.
    }

    private void publishKey() throws IOException, ErrnoException {
        // Only the shell user (including scoped adb) should be able to inject input.
        Path dir = Paths.get("/data/local/tmp");
        Path tmp = Files.createTempFile(dir, "fastui", ".tmp");
        try {
            Os.chmod(tmp.toString(), 0600);
            Files.write(tmp, key.getBytes(StandardCharsets.US_ASCII));
            Files.move(tmp, dir.resolve("clivm-fastui.key"), StandardCopyOption.REPLACE_EXISTING);
        } finally {
            Files.deleteIfExists(tmp);
        }
    }

    private void connect() throws ReflectiveOperationException {
        if (connected) return;
        UiAutomation.class.getMethod("connect", int.class).invoke(ui,
                UiAutomation.FLAG_DONT_SUPPRESS_ACCESSIBILITY_SERVICES);
        connected = true;
        configureService();
    }

    private void configureService() {
        if (configured) return;
        AccessibilityServiceInfo info = ui.getServiceInfo();
        // The accessibility service may still be registering after connect().
        if (info == null) return;
        info.flags |= AccessibilityServiceInfo.FLAG_REPORT_VIEW_IDS
                | AccessibilityServiceInfo.FLAG_RETRIEVE_INTERACTIVE_WINDOWS;
        info.flags &= ~AccessibilityServiceInfo.FLAG_INCLUDE_NOT_IMPORTANT_VIEWS;
        ui.setServiceInfo(info);
        configured = true;
    }

    private synchronized void release() throws ReflectiveOperationException {
        if (!connected) return;
        UiAutomation.class.getMethod("disconnect").invoke(ui);
        connected = false;
        configured = false;
    }

    private synchronized void tap(int x, int y) throws IOException, ReflectiveOperationException {
        connect();
        long down = SystemClock.uptimeMillis();
        for (int action : new int[]{MotionEvent.ACTION_DOWN, MotionEvent.ACTION_UP}) {
            MotionEvent event = MotionEvent.obtain(down, SystemClock.uptimeMillis(), action, x, y, 0);
            try {
                event.setSource(InputDevice.SOURCE_TOUCHSCREEN);
                if (!ui.injectInputEvent(event, true)) throw new IOException("tap rejected");
            } finally {
                event.recycle();
            }
        }
    }

    // Text from a widget may contain characters forbidden even as XML entities.
    private static String text(CharSequence value) {
        if (value == null) return "";
        String s = value.toString();
        for (int i = 0; i < s.length();) {
            int c = s.codePointAt(i);
            if ((c < 32 && c != 9 && c != 10 && c != 13) || (c >= 0xd800 && c <= 0xdfff)
                    || c == 0xfffe || c == 0xffff) {
                return s.replaceAll("[^\\x09\\x0a\\x0d\\x20-\\ud7ff\\ue000-\\ufffd\\x{10000}-\\x{10ffff}]", "");
            }
            i += Character.charCount(c);
        }
        return s;
    }

    private static void node(XmlSerializer xml, AccessibilityNodeInfo n, Rect bounds, int depth)
            throws IOException {
        try {
            if (depth > 128) throw new IOException("excessive tree depth");
            n.getBoundsInScreen(bounds);
            xml.startTag(null, "node")
                .attribute(null, "class", text(n.getClassName()))
                .attribute(null, "text", text(n.getText()))
                .attribute(null, "content-desc", text(n.getContentDescription()))
                .attribute(null, "resource-id", text(n.getViewIdResourceName()))
                .attribute(null, "package", text(n.getPackageName()))
                .attribute(null, "enabled", Boolean.toString(n.isEnabled()))
                .attribute(null, "focused", Boolean.toString(n.isFocused()))
                .attribute(null, "checked", Boolean.toString(n.isChecked()))
                .attribute(null, "checkable", Boolean.toString(n.isCheckable()))
                .attribute(null, "clickable", Boolean.toString(n.isClickable()))
                .attribute(null, "long-clickable", Boolean.toString(n.isLongClickable()))
                .attribute(null, "scrollable", Boolean.toString(n.isScrollable()))
                .attribute(null, "visible-to-user", Boolean.toString(n.isVisibleToUser()))
                .attribute(null, "bounds", "[" + bounds.left + "," + bounds.top
                        + "][" + bounds.right + "," + bounds.bottom + "]");
            if (n.isVisibleToUser()) {
                for (int i = 0, count = n.getChildCount(); i < count; i++) {
                    AccessibilityNodeInfo child = n.getChild(i);
                    if (child != null) node(xml, child, bounds, depth + 1);
                }
            }
            xml.endTag(null, "node");
        } finally {
            n.recycle();
        }
    }

    private boolean dumpWindows(XmlSerializer xml, Rect bounds) throws IOException {
        boolean found = false;
        List<AccessibilityWindowInfo> windows = ui.getWindows();
        try {
            for (AccessibilityWindowInfo window : windows) {
                AccessibilityNodeInfo root = window.getRoot();
                if (root != null) {
                    node(xml, root, bounds, 0);
                    found = true;
                }
            }
        } finally {
            for (AccessibilityWindowInfo window : windows) window.recycle();
        }
        if (!found) {
            AccessibilityNodeInfo root = ui.getRootInActiveWindow();
            if (root == null) return false;
            node(xml, root, bounds, 0);
        }
        return true;
    }

    // Serialize one live traversal at a time. Don't wait for animated windows to settle.
    private synchronized byte[] dump() throws IOException, ReflectiveOperationException {
        connect();
        ByteArrayOutputStream bytes = new ByteArrayOutputStream(32768);
        XmlSerializer xml = Xml.newSerializer();
        xml.setOutput(bytes, "UTF-8");
        xml.startTag(null, "hierarchy").attribute(null, "rotation", "0");
        Rect bounds = new Rect();
        for (int retry = 0; ; retry++) {
            configureService();
            if (dumpWindows(xml, bounds)) break;
            if (retry == 25) throw new IOException("no active window");
            SystemClock.sleep(20);
        }
        xml.endTag(null, "hierarchy");
        xml.flush();
        return bytes.toByteArray();
    }

    private static String request(InputStream in) throws IOException {
        StringBuilder header = new StringBuilder();
        while (header.length() < 8192) {
            int c = in.read();
            if (c == -1) return null;
            header.append((char)c);
            int n = header.length();
            if (c == '\n' && n >= 4 && header.substring(n - 4).equals("\r\n\r\n")) {
                return header.toString();
            }
        }
        throw new IOException("oversized header");
    }

    private void serve(Socket socket) {
        try (Socket client = socket) {
            client.setSoTimeout(15000);
            client.setTcpNoDelay(true);
            InputStream in = new BufferedInputStream(client.getInputStream());
            OutputStream out = new BufferedOutputStream(client.getOutputStream());
            String header;
            while ((header = request(in)) != null) {
                String line = header.substring(0, header.indexOf("\r\n"));
                String status = "200 OK";
                String type = "application/json";
                byte[] body = new byte[0];
                try {
                    if (line.equals("GET /health HTTP/1.1")) {
                        body = ("{\"ok\":true,\"sdk\":" + Build.VERSION.SDK_INT + "}").getBytes(StandardCharsets.UTF_8);
                    } else if (line.equals("GET /dump HTTP/1.1")) {
                        body = dump();
                        type = "application/xml";
                    } else if (!header.contains("\r\nX-Clivm-Key: " + key + "\r\n")) {
                        status = "403 Forbidden";
                    } else if (line.equals("POST /release HTTP/1.1")) {
                        release();
                    } else if (line.startsWith("POST /tap/")) {
                        String[] xy = line.substring("POST /tap/".length(), line.lastIndexOf(' ')).split("/");
                        tap(Integer.parseInt(xy[0]), Integer.parseInt(xy[1]));
                    } else {
                        status = "404 Not Found";
                    }
                } catch (IOException | ReflectiveOperationException | RuntimeException e) {
                    e.printStackTrace(System.err);
                    status = "503 Service Unavailable";
                }
                out.write(("HTTP/1.1 " + status + "\r\nContent-Type: " + type
                        + "\r\nX-Clivm-Control: 1\r\nContent-Length: " + body.length + "\r\n\r\n")
                        .getBytes(StandardCharsets.US_ASCII));
                out.write(body);
                out.flush();
            }
        } catch (IOException ignored) {
            // Disconnected or idle forward.
        }
    }

    private void listen(int port) throws IOException, ErrnoException {
        ExecutorService workers = new ThreadPoolExecutor(4, 4, 0, TimeUnit.SECONDS,
                new ArrayBlockingQueue<>(4), new ThreadPoolExecutor.CallerRunsPolicy());
        try (ServerSocket listener = new ServerSocket(port, 4, InetAddress.getByName("127.0.0.1"))) {
            // A competing launch must not replace the running server's release key.
            publishKey();
            System.err.println("FastUI listening on port " + port);
            while (true) {
                Socket client = listener.accept();
                workers.execute(() -> serve(client));
            }
        } finally {
            workers.shutdownNow();
        }
    }

    public static void main(String[] args) throws Exception {
        int port = 17733;
        if (args.length == 2 && args[0].equals("--port")) port = Integer.parseInt(args[1]);
        System.err.println("Starting FastUI on SDK " + Build.VERSION.SDK_INT);
        Looper.prepareMainLooper();
        HandlerThread callbacks = new HandlerThread("fastui");
        callbacks.start();
        try {
            Server server = new Server(callbacks.getLooper());
            server.listen(port);
        } catch (Exception | Error e) {
            e.printStackTrace(System.err);
            throw e;
        } finally {
            callbacks.quitSafely();
        }
    }
}
