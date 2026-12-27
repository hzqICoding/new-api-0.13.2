//go:build !linux

package drainproof

import (
	"errors"
	"os"
)

type attr map[string]any

func rootOwned(os.FileInfo) bool            { return false }
func monotonic() int64                      { return 0 }
func identity() (attr, error)               { return nil, errors.New("drain proof requires Linux") }
func publish(string, attr, *observer) error { return errors.New("drain proof requires Linux") }
