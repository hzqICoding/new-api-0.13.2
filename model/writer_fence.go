package model

import (
	"context"
	"errors"
	"sync/atomic"

	"gorm.io/gorm"
)

// The writer is installed once, before a protected pool is published.
// The legacy single-node path has no cross-machine dependency.
var ErrWriterUnavailable = errors.New("writer lease unavailable")

type writerFence struct {
	epoch int64
	valid func() bool
	check func(context.Context, gorm.ConnPool) error
}

var currentWriter atomic.Pointer[writerFence]

func WriterLeaseReady() bool {
	w := currentWriter.Load()
	return w == nil || w.valid()
}

func AssertWriterLease(tx *gorm.DB) error {
	w := currentWriter.Load()
	if w == nil {
		return nil
	}
	if tx == nil || tx.Statement == nil || !w.valid() {
		return ErrWriterUnavailable
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrWriterUnavailable
	}
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	if w.check(ctx, tx.Statement.ConnPool) != nil {
		return ErrWriterUnavailable
	}
	return nil
}
