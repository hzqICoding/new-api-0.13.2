// Offline schema maintenance only. Do not call from application startup.
// The owner must provision and verify the existing wallet/log schema first.
package main

import (
	"fmt"
	"os"

	"github.com/QuantumNous/new-api/model"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "--offline-reviewed" || os.Getenv("SQL_DSN") == "" ||
		os.Getenv("LOG_SQL_DSN") != "" || os.Getenv("CARPOOL_WRITER_LEASE_ENABLED") == "true" {
		return model.ErrWalletUnavailable
	}
	db, err := gorm.Open(mysql.Open(os.Getenv("SQL_DSN")), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return model.ErrWalletUnavailable
	}
	pool, err := db.DB()
	if err != nil {
		return model.ErrWalletUnavailable
	}
	defer pool.Close()
	for _, m := range []any{&model.AdminQuotaResetOperation{}, &model.SeatTransferOperation{}, &model.SeatWalletOperation{}, &model.SeatWalletEvent{}, &model.Log{}} {
		if !db.Migrator().HasTable(m) {
			return model.ErrWalletUnavailable
		}
	}
	if err := model.MigrateSeatIsolation(db); err != nil {
		return err
	}
	if err := model.MigrateSeatCreditBinding(db); err != nil {
		return err
	}
	if err := model.MigrateMidjourneyLegacyPayment(db); err != nil {
		return err
	}
	return model.MigrateSeatResetV2(db)
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seat reset schema unavailable or maintenance scope not confirmed")
		os.Exit(1)
	}
	fmt.Println("seat reset v2 schema ready")
}
