package model

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/QuantumNous/new-api/setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	sensitiveWordsKey   = "SensitiveWords"
	sensitiveEnabledKey = "CheckSensitiveEnabled"
	sensitivePromptKey  = "CheckSensitiveOnPromptEnabled"
)

var (
	sensitiveOptionMu      sync.Mutex
	activeSensitivePolicy  atomic.Pointer[sensitive.Snapshot]
	defaultSensitiveConfig = sensitive.Config{CheckEnabled: true, CheckOnPromptEnabled: true, RawText: setting.DefaultSensitiveWords()}
	errSensitiveRead       = errors.New("sensitive policy unavailable")
	errSensitiveSave       = errors.New("sensitive policy save failed")
)

func CurrentSensitivePolicy() sensitive.Snapshot {
	if s := activeSensitivePolicy.Load(); s != nil {
		return *s
	}
	return sensitive.Snapshot{Config: defaultSensitiveConfig}
}

func isSensitiveOption(k string) bool {
	return k == sensitiveWordsKey || k == sensitiveEnabledKey || k == sensitivePromptKey
}

// The caller holds common.OptionMapRWMutex. Keep the admin representation
// separate from the normalized, deduplicated dictionary.
func setSensitiveOptionMap(cfg sensitive.Config) {
	common.OptionMap[sensitiveWordsKey] = cfg.RawText
	common.OptionMap[sensitiveEnabledKey] = strconv.FormatBool(cfg.CheckEnabled)
	common.OptionMap[sensitivePromptKey] = strconv.FormatBool(cfg.CheckOnPromptEnabled)
}

func applySensitiveOption(cfg *sensitive.Config, k, v string) error {
	switch k {
	case sensitiveWordsKey:
		cfg.RawText = v
	case sensitiveEnabledKey, sensitivePromptKey:
		if v != "true" && v != "false" {
			return &sensitive.CompileError{Line: 0, Reason: "invalid_switch"}
		}
		if k == sensitiveEnabledKey {
			cfg.CheckEnabled = v == "true"
		} else {
			cfg.CheckOnPromptEnabled = v == "true"
		}
	}
	return nil
}

func policyError(err error) error {
	reason, line := "storage_read", 0
	var ce *sensitive.CompileError
	switch {
	case errors.As(err, &ce):
		reason, line = ce.Reason, ce.Line
	case errors.Is(err, errSensitiveSave):
		reason = "storage_write"
	}
	common.SysError(fmt.Sprintf("%s event=sensitive_compile_error policy_version=%d line=%d reason=%s", sensitive.LogTag, CurrentSensitivePolicy().Version, line, reason))
	return err
}

// Suppress GORM's interpolated SQL, including driver failures and slow writes.
// Keep error details out of the admin response and the process logs.
func readOptionsForSync(onlyPolicy bool) ([]*Option, error) {
	if DB == nil {
		return nil, policyError(errSensitiveRead)
	}
	db := DB.Session(&gorm.Session{Logger: logger.Discard})
	if onlyPolicy {
		db = db.Where(clause.IN{Column: clause.Column{Name: "key"}, Values: []any{sensitiveWordsKey, sensitiveEnabledKey, sensitivePromptKey}})
	}
	var opts []*Option
	if db.Find(&opts).Error != nil {
		return nil, policyError(errSensitiveRead)
	}
	return opts, nil
}

func sensitiveConfigFromOptions(opts []*Option, overrideKey, overrideValue string) (sensitive.Config, error) {
	cfg := defaultSensitiveConfig
	for _, opt := range opts {
		if opt.Key == overrideKey {
			continue
		}
		if err := applySensitiveOption(&cfg, opt.Key, opt.Value); err != nil {
			return cfg, err
		}
	}
	if overrideKey != "" {
		if err := applySensitiveOption(&cfg, overrideKey, overrideValue); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

// All writers hold sensitiveOptionMu before taking the option map lock.
// Requests never acquire either lock.
func publishSensitivePolicy(s sensitive.Snapshot) {
	common.OptionMapRWMutex.Lock()
	defer common.OptionMapRWMutex.Unlock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	setSensitiveOptionMap(s.Config)
	activeSensitivePolicy.Store(&s)
}

func reloadSensitivePolicy(opts []*Option) {
	cfg, err := sensitiveConfigFromOptions(opts, "", "")
	if err != nil {
		policyError(err)
		return
	}
	old := CurrentSensitivePolicy()
	next, err := old.Prepare(cfg)
	if err != nil {
		policyError(err)
		return
	}
	if next.Version != old.Version {
		publishSensitivePolicy(next)
	}
}

func saveSensitiveOption(key, value string) error {
	sensitiveOptionMu.Lock()
	defer sensitiveOptionMu.Unlock()
	old := CurrentSensitivePolicy()
	cfg := old.Config
	if old.State == sensitive.Uninitialized {
		// A repair before the first successful sync must keep the other two options.
		opts, err := readOptionsForSync(true)
		if err != nil {
			return err
		}
		cfg, err = sensitiveConfigFromOptions(opts, key, value)
		if err != nil {
			return policyError(err)
		}
	} else if err := applySensitiveOption(&cfg, key, value); err != nil {
		return policyError(err)
	}
	next, err := old.Prepare(cfg)
	if err != nil {
		return policyError(err)
	}
	if next.Version == old.Version {
		return nil
	}
	if DB == nil {
		return policyError(errSensitiveSave)
	}
	// A single upsert avoids publishing or leaving behind an empty placeholder.
	db := DB.Session(&gorm.Session{Logger: logger.Discard})
	op := &Option{Key: key, Value: value}
	if err := db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "key"}}, DoUpdates: clause.AssignmentColumns([]string{"value"})}).Create(op).Error; err != nil {
		return policyError(errSensitiveSave)
	}
	publishSensitivePolicy(next)
	return nil
}
