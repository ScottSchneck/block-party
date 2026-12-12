// Block Party LAN helper, loaded into a Bedrock Dedicated Server with
// LD_PRELOAD when the server is shown under LAN Games.
//
// Consoles look for LAN games on UDP port 7551, and only one socket per
// address can answer there: the panel's, which shows the console server list
// and every server switched on. So this moves the server's own LAN socket
// (the one it binds to port 7551) to a private address the panel picked,
// 127.0.0.1:BLOCKPARTY_LAN_PORT. The panel passes consoles' LAN searches and
// joins to it there, and its answers back. Searches the server sends out
// itself from that socket (broadcasts) are dropped: they couldn't leave a
// private address, and the panel does the searching for it.
//
// Nothing else changes: other sockets, including the server's game traffic,
// are left alone. Without BLOCKPARTY_LAN_PORT the helper does nothing.

#define _GNU_SOURCE
#include <arpa/inet.h>
#include <dlfcn.h>
#include <errno.h>
#include <netinet/in.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#define LAN_PORT 7551
#define MAX_FD 65536

static _Atomic unsigned char moved[MAX_FD];

static int (*real_bind)(int, const struct sockaddr *, socklen_t);
static ssize_t (*real_sendto)(int, const void *, size_t, int, const struct sockaddr *, socklen_t);
static ssize_t (*real_sendmsg)(int, const struct msghdr *, int);
static int (*real_close)(int);

static void say(const char *msg) {
	// stderr goes to the server's console in the panel.
	(void)!write(2, msg, strlen(msg));
}

static int target_port(void) {
	const char *v = getenv("BLOCKPARTY_LAN_PORT");
	if (!v || !*v) return 0;
	long p = strtol(v, NULL, 10);
	return (p > 0 && p < 65536) ? (int)p : 0;
}

static int is_udp(int fd) {
	int type = 0;
	socklen_t n = sizeof type;
	return getsockopt(fd, SOL_SOCKET, SO_TYPE, &type, &n) == 0 && type == SOCK_DGRAM;
}

int bind(int fd, const struct sockaddr *addr, socklen_t len) {
	if (!real_bind) real_bind = dlsym(RTLD_NEXT, "bind");
	int port = target_port();
	if (!port || !addr || !is_udp(fd)) return real_bind(fd, addr, len);

	char line[160];
	if (addr->sa_family == AF_INET && len >= (socklen_t)sizeof(struct sockaddr_in)) {
		struct sockaddr_in a;
		memcpy(&a, addr, sizeof a);
		if (ntohs(a.sin_port) != LAN_PORT) return real_bind(fd, addr, len);
		a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
		a.sin_port = htons((unsigned short)port);
		int r = real_bind(fd, (struct sockaddr *)&a, sizeof a);
		if (r == 0 && fd >= 0 && fd < MAX_FD) moved[fd] = 1;
		snprintf(line, sizeof line, "[Block Party] LAN socket moved to 127.0.0.1:%d%s\n", port, r == 0 ? "" : " (failed)");
		say(line);
		return r;
	}
	if (addr->sa_family == AF_INET6 && len >= (socklen_t)sizeof(struct sockaddr_in6)) {
		struct sockaddr_in6 a;
		memcpy(&a, addr, sizeof a);
		if (ntohs(a.sin6_port) != LAN_PORT) return real_bind(fd, addr, len);
		// IPv4 on this IPv6 socket, so the panel reaches it at 127.0.0.1.
		int off = 0;
		setsockopt(fd, IPPROTO_IPV6, IPV6_V6ONLY, &off, sizeof off);
		memset(&a.sin6_addr, 0, sizeof a.sin6_addr);
		a.sin6_addr.s6_addr[10] = 0xff;
		a.sin6_addr.s6_addr[11] = 0xff;
		a.sin6_addr.s6_addr[12] = 127;
		a.sin6_addr.s6_addr[15] = 1;
		a.sin6_port = htons((unsigned short)port);
		int r = real_bind(fd, (struct sockaddr *)&a, sizeof a);
		if (r == 0 && fd >= 0 && fd < MAX_FD) moved[fd] = 1;
		snprintf(line, sizeof line, "[Block Party] LAN socket (IPv6) moved to 127.0.0.1:%d%s\n", port, r == 0 ? "" : " (failed)");
		say(line);
		return r;
	}
	return real_bind(fd, addr, len);
}

// loopback reports whether a destination is on this machine (the panel).
static int loopback(const struct sockaddr *d) {
	if (!d) return 1; // connected socket: leave it
	if (d->sa_family == AF_INET) {
		const struct sockaddr_in *a = (const struct sockaddr_in *)d;
		return (ntohl(a->sin_addr.s_addr) >> 24) == 127;
	}
	if (d->sa_family == AF_INET6) {
		const struct sockaddr_in6 *a = (const struct sockaddr_in6 *)d;
		if (IN6_IS_ADDR_LOOPBACK(&a->sin6_addr)) return 1;
		return IN6_IS_ADDR_V4MAPPED(&a->sin6_addr) && a->sin6_addr.s6_addr[12] == 127;
	}
	return 1;
}

ssize_t sendto(int fd, const void *buf, size_t len, int flags, const struct sockaddr *dest, socklen_t dlen) {
	if (!real_sendto) real_sendto = dlsym(RTLD_NEXT, "sendto");
	if (fd >= 0 && fd < MAX_FD && moved[fd] && !loopback(dest)) return (ssize_t)len;
	return real_sendto(fd, buf, len, flags, dest, dlen);
}

ssize_t sendmsg(int fd, const struct msghdr *msg, int flags) {
	if (!real_sendmsg) real_sendmsg = dlsym(RTLD_NEXT, "sendmsg");
	if (fd >= 0 && fd < MAX_FD && moved[fd] && msg && !loopback((const struct sockaddr *)msg->msg_name)) {
		size_t n = 0;
		for (size_t i = 0; i < msg->msg_iovlen; i++) n += msg->msg_iov[i].iov_len;
		return (ssize_t)n;
	}
	return real_sendmsg(fd, msg, flags);
}

int close(int fd) {
	if (!real_close) real_close = dlsym(RTLD_NEXT, "close");
	if (fd >= 0 && fd < MAX_FD) moved[fd] = 0;
	return real_close(fd);
}
