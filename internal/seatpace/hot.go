package seatpace

import (
	"github.com/QuantumNous/new-api/common"
	"os"
	"path/filepath"
	"sync"
)

var fileMu sync.Mutex

func Encoded(c Config) ([]byte, error) {
	if c.Groups == nil {
		c.Groups = Defaults().Groups
	}
	seen := map[int]bool{}
	for _, ids := range [][]int{c.Enforce, c.Exempt} {
		for _, id := range ids {
			if id <= 0 || seen[id] {
				return nil, errInvalid
			}
			seen[id] = true
		}
	}
	data, err := common.Marshal(c)
	if err != nil {
		return nil, err
	}
	if c.Tier1.Fast <= 0 || c.Tier1.Hour <= 0 || c.Tier2.Extreme <= 0 || c.Tier2.ExtremeHour <= 0 {
		return nil, errInvalid
	}
	_, err = compile(data)
	return data, err
}
func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".pacing-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Apply runs a validated change under the same lock as the file watcher.
// Restore the old file if the options transaction fails.
func Apply(data []byte, commit func() error) error {
	fileMu.Lock()
	defer fileMu.Unlock()
	path := os.Getenv(ConfigEnv)
	if data == nil {
		return commit()
	}
	if _, err := compile(data); err != nil {
		return err
	}
	var old []byte
	if path != "" {
		if !filepath.IsAbs(path) {
			return errInvalid
		}
		old = load(path)
		if _, err := os.Lstat(path); old == nil && !os.IsNotExist(err) {
			return errInvalid
		}
		if err := writeFile(path, data); err != nil {
			return err
		}
	}
	if err := commit(); err != nil {
		if path != "" {
			if old != nil {
				if e := writeFile(path, old); e != nil {
					return e
				}
			} else if e := os.Remove(path); e != nil {
				return e
			}
		}
		return err
	}
	return Default.Configure(data)
}
