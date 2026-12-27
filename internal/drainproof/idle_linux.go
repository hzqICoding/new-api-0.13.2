//go:build linux

package drainproof

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type attr map[string]any

func monotonic() int64 {
	var t unix.Timespec
	if unix.ClockGettime(unix.CLOCK_MONOTONIC, &t) != nil {
		return 0
	}
	return t.Nano()
}
func rootOwned(i os.FileInfo) bool {
	st, ok := i.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0 && os.Geteuid() == 0
}
func identity() (attr, error) {
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil {
		return nil, e
	}
	raw, e := os.ReadFile("/proc/self/stat")
	if e != nil {
		return nil, e
	}
	f := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	if len(f) < 20 {
		return nil, errors.New("proc metadata unavailable")
	}
	ticks, e := strconv.ParseUint(f[19], 10, 64)
	if e != nil {
		return nil, e
	}
	var ns unix.Stat_t
	if err := unix.Stat("/proc/self/ns/net", &ns); err != nil {
		return nil, err
	}
	return attr{"pid": os.Getpid(), "schema": 1, "boot_id": strings.TrimSpace(string(boot)), "process_start_ticks": ticks, "netns_inode": ns.Ino}, nil
}
func (c *conn) proof(now int64) attr {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.disabled || c.active || c.lastIdle <= 0 || now-c.lastIdle < 2_000_000_000 || c.read != 0 {
		return nil
	}
	tcp, ok := c.Conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	sock, e := tcp.SyscallConn()
	if e != nil {
		return nil
	}
	var result attr
	err := sock.Control(func(fd uintptr) {
		var st unix.Stat_t
		if unix.Fstat(int(fd), &st) != nil {
			return
		}
		cookie, e := unix.GetsockoptUint64(int(fd), unix.SOL_SOCKET, unix.SO_COOKIE)
		if e != nil || cookie == 0 {
			return
		}
		t, e := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		if e != nil || t.Bytes_received != c.completed || t.Bytes_sent == 0 || t.Unacked != 0 {
			return
		}
		result = attr{"inode": st.Ino, "cookie": strconv.FormatUint(cookie, 16), "protocol": "http/1.1", "state": "idle",
			"request_complete": true, "response_complete": true, "no_pending_input": true, "idle_since_ns": c.lastIdle,
			"bytes_sent": t.Bytes_sent, "bytes_received": t.Bytes_received}
	})
	if err != nil {
		return nil
	}
	return result
}
func publish(path string, id attr, o *observer) error {
	now := monotonic()
	items := make([]attr, 0)
	o.conns.Range(func(k, v any) bool {
		if r := k.(*conn).proof(now); r != nil {
			items = append(items, r)
		}
		return len(items) < 2000
	})
	id["sample_ns"] = now
	id["connections"] = items
	out, e := common.Marshal(id)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".idle-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(out)
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
