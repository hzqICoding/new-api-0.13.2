package writerlease

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The file is provisioned out of band on local, durable storage. A container
// receives a read-only bind of the directory, never the key in its environment.
// Never generate a replacement key, fetch a binding from SQL or delete a
// "stale" lock. The kernel releases ownership on last close, even on SIGKILL.
const stateEnv = "CARPOOL_WRITER_INSTANCE_FILE"

type instance struct {
	file    *os.File
	binding string
}

func openInstance(path string, cfg Config) (*instance, error) {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path ||
		!safeName.MatchString(cfg.Service) || !safeName.MatchString(cfg.Holder) || cfg.Epoch <= 0 {
		return nil, ErrStopped
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, ErrStopped
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil || !parent.IsDir() {
		return nil, ErrStopped
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != 32 {
		return nil, ErrStopped
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrStopped
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
		}
	}()
	cur, err := f.Stat()
	if err != nil || !os.SameFile(st, cur) || !cur.Mode().IsRegular() || cur.Size() != 32 {
		return nil, ErrStopped
	}
	// Bind to the installed file as well as the machine. Copying the env,
	// program, or even the key bytes to another inode is not a restart.
	node, serial, err := lockIdentity(f, parent, cur)
	if err != nil || node == "" || serial == 0 {
		return nil, ErrStopped
	}
	var seed [32]byte
	defer clear(seed[:])
	if _, err = io.ReadFull(f, seed[:]); err != nil || seed == [32]byte{} {
		return nil, ErrStopped
	}
	ok = true
	return &instance{file: f, binding: instanceBinding(cfg, node, serial, seed[:])}, nil
}

func instanceBinding(cfg Config, node string, serial uint64, seed []byte) string {
	h := sha256.New()
	fmt.Fprintf(h, "writer-v2\x00%s\x00%s\x00%d\x00%s\x00%d\x00", cfg.Service, cfg.Holder, cfg.Epoch, strings.TrimSpace(node), serial)
	h.Write(seed)
	return hex.EncodeToString(h.Sum(nil))
}

// The file object is retained across all renewals. Never unlock after a
// transient SQL error, a cancelled request, or a mere watchdog notification.
func (g *Guard) Close() {
	if g == nil {
		return
	}
	g.Stop()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.instance != nil {
		_ = g.instance.file.Close()
	}
}

// InstanceID is for offline enrollment before the first grant. The returned
// public commitment is scoped to this service, machine, holder and epoch.
// Do not expose it in health probes or logs.
func InstanceID(path string, cfg Config) (string, error) {
	i, err := openInstance(path, cfg)
	if err != nil {
		return "", err
	}
	if err = i.file.Close(); err != nil {
		return "", ErrStopped
	}
	return i.binding, nil
}
