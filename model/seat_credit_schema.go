package model

import "gorm.io/gorm"

// Add only the credit receipt binding. Never rewrite historical receipts.
func MigrateSeatCreditBinding(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&AdminQuotaResetOperation{}) {
		return ErrWalletUnavailable
	}
	if !db.Migrator().HasColumn(&AdminQuotaResetOperation{}, "credit_binding") {
		if err := db.Migrator().AddColumn(&AdminQuotaResetOperation{}, "CreditBinding"); err != nil {
			return err
		}
	}
	if !SeatCreditSchemaReady(db) {
		return ErrWalletUnavailable
	}
	return nil
}

func SeatCreditSchemaReady(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	if db.Dialector.Name() != "mysql" {
		return db.Migrator().HasColumn(&AdminQuotaResetOperation{}, "credit_binding")
	}
	var n int64
	return db.Raw("SELECT count(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='admin_quota_reset_operations' AND column_name='credit_binding' AND data_type='varchar' AND character_maximum_length=64 AND is_nullable='NO' AND column_default=''").Scan(&n).Error == nil && n == 1
}
