package main

import (
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"ori/internal/bulkimport"
	"ori/internal/console"
	"ori/internal/platform/events"
	"ori/internal/platform/job"
	"ori/internal/risk"
)

type bulkImportMaintainer interface {
	bulkimport.WorkerStore
	bulkimport.CleanupStore
}

// newConfiguredBulkImportStore 构造批量导入仓储，并在启用风控时挂载 Link.BulkCreatedEvent 的批量风控入队钩子。
func newConfiguredBulkImportStore(db *sql.DB, f StoreFeatures) *bulkimport.Store {
	if f.RiskScan {
		return bulkimport.NewStore(db, bulkimport.WithTxHooks(risk.ScanHook()))
	}
	return bulkimport.NewStore(db)
}

type bulkImportWorkerModule struct {
	store           bulkImportMaintainer
	events          events.Publisher
	cleanupInterval time.Duration
	staleTimeout    time.Duration
	retention       time.Duration
	registry        *prometheus.Registry
	logger          *slog.Logger
}

func (m bulkImportWorkerModule) Name() string { return console.ModuleBulkImport }

func (m bulkImportWorkerModule) RegisterWorker(r WorkerRegistrar) error {
	if m.store == nil {
		return errors.New("bulkimport store is nil")
	}
	r.Handle(job.KindLinkBulkImport, bulkimport.NewWorkerHandler(bulkimport.WorkerHandlerOptions{
		Store:    m.store,
		Events:   m.events,
		Registry: m.registry,
		Logger:   m.logger,
	}))
	r.Periodic(bulkimport.NewCleanupTask(m.store, bulkimport.CleanupOptions{
		Interval:     m.cleanupInterval,
		StaleTimeout: m.staleTimeout,
		Retention:    m.retention,
	}))
	return nil
}
