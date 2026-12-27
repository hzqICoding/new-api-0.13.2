// Local operator tool. Never infer a settlement from a missing response.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"os"
	"regexp"
	"time"
)

func run() error {
	action := flag.String("action", "audit", "audit, pending, settle, refund, adjust, unknown")
	op := flag.String("operation", "", "server-side operation digest")
	amount := flag.Int("actual", -1, "verified final amount in integer quota units")
	confirm := flag.String("confirm", "", "repeat the exact operation digest to apply an evidence-based decision")
	flag.Parse()
	dsn := os.Getenv("SQL_DSN")
	if dsn == "" || os.Getenv("LOG_SQL_DSN") != "" {
		return model.ErrWriterUnavailable
	}
	readonly := *action == "audit" || *action == "pending"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var result any
	if readonly {
		// Opening the normal application here would run migration/lease renewal.
		db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			return model.ErrWriterUnavailable
		}
		raw, err := db.DB()
		if err != nil {
			return model.ErrWriterUnavailable
		}
		defer raw.Close()
		model.DB, model.LOG_DB = db, db
		if *action == "audit" {
			result, err = model.SeatWalletAudit(ctx)
		} else {
			result, err = model.PendingSeatWalletOperations(ctx, 200)
		}
		if err != nil {
			return model.ErrWalletUnavailable
		}
	} else {
		if *confirm != *op || !regexp.MustCompile("^[a-f0-9]{64}$").MatchString(*op) ||
			os.Getenv("CARPOOL_WRITER_LEASE_ENABLED") != "true" || !model.DurableSeatWalletEnabled() {
			return model.ErrWriterUnavailable
		}
		switch *action {
		case "refund", "unknown":
			if *amount != 0 {
				return model.ErrWalletConflict
			}
		case "settle", "adjust":
			if *amount < 0 {
				return model.ErrWalletConflict
			}
		default:
			return model.ErrWalletConflict
		}
		closeMaintenance, err := model.OpenWalletMaintenance(dsn)
		if err != nil {
			return model.ErrWriterUnavailable
		}
		defer closeMaintenance()
		if model.ResolveSeatWallet(ctx, *op, *action, *amount) != nil {
			return model.ErrWalletConflict
		}
		result = map[string]any{"applied": true, "action": *action}
	}
	b, err := common.Marshal(result)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}
func main() {
	if run() != nil {
		fmt.Fprintln(os.Stderr, "wallet review failed; check database, generation, operation state and evidence")
		os.Exit(1)
	}
}
