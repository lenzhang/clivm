// clivm-touch is an extension of HarmonyOS's uitest. It presses, moves and
// lifts a finger as a share viewer does it. The commands of the guest's shell
// only make whole gestures: uinput -T -m, for one, lifts the finger after
// every movement.
//
//   uitest start-daemon singleness --extension-name clivm-touch.so SOCKET TOKEN
//
// It serves one connection to the abstract socket SOCKET, which hdc forwards,
// and ends with it. The first line must be TOKEN, and it answers "ready".
// Each further line is "d X Y", "m X Y" or "u X Y" in pixels of the screen.
//
// The structures are those of uitest/addon/extension_c_api.h in
// https://github.com/openharmony/testfwk_arkxtest (Apache License 2.0).
#include <poll.h>
#include <stdarg.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

typedef struct { const char *data; size_t size; } Text;
typedef struct { uint8_t *data; size_t capacity; size_t *size; } Buffer;
typedef void (*Callback)(Text);
typedef struct {
	int32_t (*call)(Text, Buffer, bool *);
	int32_t (*set_handler)(Callback);
	int32_t (*touch)(int32_t stage, int32_t x, int32_t y);
	int32_t (*start_capture)(Text, Callback, Text);
	int32_t (*stop_capture)(Text);
	int32_t (*mouse)(int32_t, int32_t, int32_t, int32_t);
	void *later[8]; // room for functions that newer versions add
} Functions;
typedef struct {
	int32_t (*version)(Buffer);
	int32_t (*log)(int32_t, Text, Text, va_list);
	int32_t (*last_error)(int32_t *, Buffer);
	int32_t (*functions)(Functions *);
} Port;

enum { DOWN = 1, MOVE, UP };

static Functions uitest;
static char name[100], token[100];

int32_t UiTestExtension_OnInit(Port port, size_t argc, char **argv) {
	if (argc != 2 || strlen(argv[0]) >= sizeof name || strlen(argv[1]) >= sizeof token) return -1;
	strcpy(name, argv[0]);
	strcpy(token, argv[1]);
	return port.functions(&uitest) || !uitest.touch ? -1 : 0;
}

static int accept_one(void) {
	struct sockaddr_un addr = {.sun_family = AF_UNIX};
	size_t n = strlen(name);
	memcpy(addr.sun_path + 1, name, n);
	int s = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0), c = -1;
	struct pollfd p = {.fd = s, .events = POLLIN};
	if (s >= 0 && !bind(s, (void *)&addr, offsetof(struct sockaddr_un, sun_path) + 1 + n) && !listen(s, 1) && poll(&p, 1, 15000) == 1)
		c = accept4(s, NULL, NULL, SOCK_CLOEXEC);
	close(s);
	return c;
}

int32_t UiTestExtension_OnRun(void) {
	int c = accept_one();
	FILE *f = c < 0 ? NULL : fdopen(c, "r");
	char line[128], kind;
	int x = 0, y = 0, held = 0;
	if (!f) return -1;
	if (fgets(line, sizeof line, f)) {
		line[strcspn(line, "\n")] = 0;
		if (!strcmp(line, token) && write(c, "ready\n", 6) == 6)
			while (fgets(line, sizeof line, f) && sscanf(line, "%c %d %d", &kind, &x, &y) == 3) {
				if (kind == 'd') held = 1;
				else if (!held) continue;
				if (kind == 'u') held = 0;
				uitest.touch(kind == 'd' ? DOWN : kind == 'm' ? MOVE : UP, x, y);
			}
	}
	if (held) uitest.touch(UP, x, y);
	fclose(f);
	return 0;
}
