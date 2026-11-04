package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/SteelMorgan/1c-log-checker/internal/circuitbreaker"
	"github.com/SteelMorgan/1c-log-checker/internal/config"
	"github.com/SteelMorgan/1c-log-checker/internal/domain"
	"github.com/SteelMorgan/1c-log-checker/internal/logreader"
	"github.com/SteelMorgan/1c-log-checker/internal/logreader/eventlog"
	"github.com/SteelMorgan/1c-log-checker/internal/mapping"
	"github.com/SteelMorgan/1c-log-checker/internal/metrics"
	"github.com/SteelMorgan/1c-log-checker/internal/offset"
	"github.com/SteelMorgan/1c-log-checker/internal/queue"
	"github.com/SteelMorgan/1c-log-checker/internal/retry"
	"github.com/SteelMorgan/1c-log-checker/internal/techlog"
	"github.com/SteelMorgan/1c-log-checker/internal/workerlimit"
	"github.com/SteelMorgan/1c-log-checker/internal/writer"
	"github.com/rs/zerolog/log"
)

// ParserService orchestrates log parsing workers
type ParserService struct {
	cfg           *config.Config
	offsetStore   offset.OffsetStore
	writer        writer.BatchWriter
	chConn        clickhouse.Conn // ClickHouse connection for workers (nil if ReadOnly)
	debugFile     *os.File        // File for saving all parsed records
	debugMutex    sync.Mutex
	debugCount    int64 // Counter for records written to debug file (atomic)
	workerLimiter *workerlimit.Limiter

	// Error handling
	dlq            *queue.DeadLetterQueue
	circuitBreaker *circuitbreaker.CircuitBreaker
	retryCfg       retry.Config

	// Metrics (atomic for thread safety)
	failedRecords  int64
	successRecords int64

	wg sync.WaitGroup
	//++agent TASK-225 [04.11.2026 16:45:00]
	techLogWG sync.WaitGroup
	//++agent TASK-225
}

// NewParserService creates a new parser service
func NewParserService(cfg *config.Config) (*ParserService, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}

	maxGlobalWorkers := cfg.MaxGlobalWorkers
	if maxGlobalWorkers <= 0 {
		maxGlobalWorkers = cfg.MaxWorkers
		if maxGlobalWorkers <= 0 {
			maxGlobalWorkers = 4
		}
	}
	limiter := workerlimit.New(maxGlobalWorkers)
	log.Info().Int("max_global_workers", maxGlobalWorkers).Msg("Global worker limiter enabled")

	// Initialize offset storage
	offsetStore, err := offset.NewBoltDBStore("offsets/parser.db")
	if err != nil {
		return nil, fmt.Errorf("failed to create offset store: %w", err)
	}

	// Connect to ClickHouse (if not in READ_ONLY mode)
	var batchWriter writer.BatchWriter
	var chConn clickhouse.Conn
	var retryCfg retry.Config

	if !cfg.ReadOnly {
		conn, err := clickhouse.Open(&clickhouse.Options{
			Addr: []string{fmt.Sprintf("%s:%d", cfg.ClickHouseHost, cfg.ClickHousePort)},
			Auth: clickhouse.Auth{
				Database: cfg.ClickHouseDB,
				Username: cfg.ClickHouseUser,
				Password: cfg.ClickHousePass,
			},
		})
		if err != nil {
			offsetStore.Close()
			return nil, fmt.Errorf("failed to connect to clickhouse: %w", err)
		}
		chConn = conn

		// Create retry configuration from config
		retryCfg = retry.Config{
			MaxAttempts:     cfg.RetryMaxAttempts,
			InitialDelay:    time.Duration(cfg.RetryInitialDelay) * time.Millisecond,
			MaxDelay:        time.Duration(cfg.RetryMaxDelay) * time.Millisecond,
			Multiplier:      cfg.RetryMultiplier,
			RetryableErrors: retry.DefaultConfig().RetryableErrors,
		}

		batchWriter = writer.NewClickHouseWriterWithRetry(conn, writer.BatchConfig{
			MaxSize:             cfg.BatchSize,
			FlushTimeout:        int64(cfg.BatchFlushTimeout),
			EnableDeduplication: cfg.EnableDeduplication,
		}, retryCfg)
	} else {
		// Use default retry config for read-only mode
		retryCfg = retry.DefaultConfig()
	}

	// Initialize dead letter queue
	dlq, err := queue.NewDeadLetterQueue("/app/logs/dlq")
	if err != nil {
		log.Warn().Err(err).Msg("Failed to initialize dead letter queue, failed records will be lost")
		dlq = nil
	}

	// Initialize circuit breaker (5 failures, 30s reset timeout)
	circuitBreaker := circuitbreaker.NewCircuitBreaker(5, 30*time.Second)

	// Open debug file for saving all parsed records (only if LOG_LEVEL=debug)
	var debugFile *os.File
	if cfg.LogLevel == "debug" {
		debugFile, err = os.OpenFile("/app/logs/parser_all_records.jsonl", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to open debug file, records won't be saved")
			debugFile = nil
		} else {
			log.Info().
				Str("file", "parser_all_records.jsonl").
				Msg("Debug mode enabled: All parsed records will be saved")
		}
	}

	return &ParserService{
		cfg:            cfg,
		offsetStore:    offsetStore,
		writer:         batchWriter,
		chConn:         chConn,
		debugFile:      debugFile,
		workerLimiter:  limiter,
		dlq:            dlq,
		circuitBreaker: circuitBreaker,
		retryCfg:       retryCfg,
	}, nil
}

// Start starts the parser service
func (s *ParserService) Start(ctx context.Context) error {
	log.Info().
		Bool("read_only", s.cfg.ReadOnly).
		Int("event_log_dirs", len(s.cfg.LogDirs)).
		Int("tech_log_dirs", len(s.cfg.TechLogDirs)).
		Msg("Parser service starting...")

	if s.writer != nil {
		interval := time.Duration(s.cfg.BatchFlushTimeout) * time.Millisecond
		if interval <= 0 {
			interval = time.Second
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := s.writer.Flush(ctx); err != nil {
						log.Error().Err(err).Msg("Failed to flush pending parser batches")
					}
				}
			}
		}()
	}

	// Scan for event logs
	if len(s.cfg.LogDirs) > 0 {
		locations, err := logreader.ScanForLogs(s.cfg.LogDirs)
		if err != nil {
			log.Error().Err(err).Msg("Failed to scan for event logs")
		} else {
			log.Info().Int("locations", len(locations)).Msg("Found event log locations")

			// Каноническая атрибуция из trusted source/IB mapping до записи новых строк.
			cm, mapErr := mapping.LoadClusterMap(s.cfg.ClusterMapPath)
			if mapErr != nil {
				return fmt.Errorf("load ingest source mapping: %w", mapErr)
			}
			if _, mapErr = mapping.NewSourceRegistry(cm, s.cfg.SourcesFile, s.cfg.TechLogConfigDir, s.cfg.TechLogDirs); mapErr != nil {
				return mapErr
			}
			for i := range locations {
				canonical, e := cm.CanonicalCluster(locations[i].BasePath, locations[i].InfobaseGUID, locations[i].ClusterGUID)
				if e != nil {
					return e
				}
				locations[i].ClusterGUID = canonical
				locations[i].ClusterName = cm.GetClusterName(canonical)
			}
			if s.cfg.InitialOffsetMode == "tail" {
				store, ok := s.offsetStore.(*offset.BoltDBStore)
				if !ok {
					return fmt.Errorf("tail mode requires BoltDB offsets")
				}
				if err := eventlog.InitializeTailRoots(ctx, store, s.cfg.InitialOffsetRoots, locations); err != nil {
					return fmt.Errorf("initialize eventlog tail: %w", err)
				}
			}
			// Start reader for each location
			for _, loc := range locations {
				s.wg.Add(1)
				go func(location logreader.LogLocation) {
					defer s.wg.Done()
					s.runEventLogReader(ctx, location)
				}(loc)
			}
		}
	}

	//**agent TASK-225 [04.11.2026 16:45:00]
	// UUID-каталоги возникают при первом включении ТЖ, уже после запуска parser.
	s.wg.Add(1)
	s.techLogWG.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.techLogWG.Done()
		s.discoverTechLogTailers(ctx, 30*time.Second, s.runTechLogTailer)
	}()
	//**agent TASK-225

	log.Info().Msg("Parser service workers started")

	// Wait for context cancellation
	<-ctx.Done()

	log.Info().Msg("Parser service context cancelled, waiting for workers...")
	s.wg.Wait()

	return ctx.Err()
}

// Stop stops the parser service gracefully
// This MUST be called to release BoltDB file lock
func (s *ParserService) Stop() error {
	log.Info().Msg("Parser service stopping...")

	//++agent TASK-225 [04.11.2026 16:45:00]
	// Только techlog workers должны закончить bounded checkpoint до закрытия writer.
	s.techLogWG.Wait()
	//++agent TASK-225
	// Flush pending batches first
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			log.Error().Err(err).Msg("Error flushing writer")
		}
	}

	// Close offset store - CRITICAL: releases BoltDB file lock
	if s.offsetStore != nil {
		if err := s.offsetStore.Close(); err != nil {
			log.Error().Err(err).Msg("Error closing offset store")
			return err // Return error so caller knows cleanup failed
		}
		log.Debug().Msg("Offset store closed, BoltDB file unlocked")
	}

	// Close debug file
	if s.debugFile != nil {
		if err := s.debugFile.Close(); err != nil {
			log.Warn().Err(err).Msg("Failed to close debug file")
		} else {
			totalRecords := atomic.LoadInt64(&s.debugCount)
			log.Info().
				Str("file", "parser_all_records.jsonl").
				Int64("total_records", totalRecords).
				Msg("All parsed records saved to debug file")
		}
	}

	// Close dead letter queue
	if s.dlq != nil {
		if err := s.dlq.Close(); err != nil {
			log.Error().Err(err).Msg("Failed to close dead letter queue")
		}
	}

	// Log final statistics
	successCount := atomic.LoadInt64(&s.successRecords)
	failedCount := atomic.LoadInt64(&s.failedRecords)

	// Update circuit breaker metric
	cbState := s.circuitBreaker.GetState()
	stateValue := 0
	switch cbState {
	case circuitbreaker.StateOpen:
		stateValue = 1
	case circuitbreaker.StateHalfOpen:
		stateValue = 2
	}
	metrics.SetCircuitBreakerState("clickhouse", stateValue)

	log.Info().
		Int64("success_records", successCount).
		Int64("failed_records", failedCount).
		Interface("circuit_breaker_stats", s.circuitBreaker.GetStats()).
		Msg("Parser service statistics")

	log.Info().Msg("Parser service stopped")
	return nil
}

// GetClickHouseConn returns the ClickHouse connection (for health checks)
func (s *ParserService) GetClickHouseConn() clickhouse.Conn {
	return s.chConn
}

// runEventLogReader runs an event log reader for a location
func (s *ParserService) runEventLogReader(ctx context.Context, location logreader.LogLocation) {
	// Start timing for entire parsing process (from file read to ClickHouse write)
	parsingStartTime := time.Now()

	log.Info().
		Str("cluster_guid", location.ClusterGUID).
		Str("cluster_name", location.ClusterName).
		Str("infobase_guid", location.InfobaseGUID).
		Str("infobase_name", location.InfobaseName).
		Str("path", location.BasePath).
		Int("lgp_files", len(location.LgpFiles)).
		Msg("Starting event log reader")

	// Create direct file parsing reader
	// Note: InfobaseName will be empty (not available from 1C files directly)
	reader, err := s.createDirectReader(location, location.ClusterName, location.InfobaseName)
	if err != nil {
		log.Error().Err(err).Msg("Failed to create direct reader")
		return
	}

	defer reader.Close()

	// Open reader
	if err := reader.Open(ctx); err != nil {
		log.Error().Err(err).Msg("Failed to open event log reader")
		return
	}

	// Read and process events
	batchCount := 0

	for {
		select {
		case <-ctx.Done():
			// Flush pending records
			if !s.cfg.ReadOnly && s.writer != nil {
				if err := s.writer.Flush(ctx); err != nil {
					log.Error().Err(err).Msg("Failed to flush writer")
				}
			}
			return
		default:
			// Read next record
			record, err := reader.Read(ctx)
			if err != nil {
				if err == io.EOF || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "end of stream") {
					// Flush pending records before waiting for new data
					if !s.cfg.ReadOnly && s.writer != nil {
						if err := s.writer.Flush(ctx); err != nil {
							log.Error().Err(err).Msg("Failed to flush writer at EOF")
						} else {
							log.Debug().Msg("Flushed pending records at EOF")
						}
					}

					// End of stream - in READ_ONLY mode, we're done
					if s.cfg.ReadOnly {
						// Flush any remaining records before calculating final stats
						if s.writer != nil {
							if err := s.writer.Flush(ctx); err != nil {
								log.Error().Err(err).Msg("Failed to flush writer at end of parsing")
							}
						}

						// Calculate total parsing time (from file read to ClickHouse write completion)
						totalParsingTime := time.Since(parsingStartTime)
						totalRecords := atomic.LoadInt64(&s.debugCount)
						recordsPerSec := float64(totalRecords) / totalParsingTime.Seconds()

						log.Info().
							Str("cluster_name", location.ClusterName).
							Str("infobase_name", location.InfobaseName).
							Int("lgp_files", len(location.LgpFiles)).
							Dur("total_parsing_time", totalParsingTime).
							Int64("total_records_parsed", totalRecords).
							Float64("records_per_second", recordsPerSec).
							Msg("Parsing completed: All records processed and written to ClickHouse")

						// Write performance metrics to ClickHouse (in READ_ONLY mode, writer may be nil)
						if s.writer != nil {
							metrics := &domain.ParserMetrics{
								Timestamp:        time.Now(),
								ParserType:       "event_log",
								ClusterGUID:      location.ClusterGUID,
								ClusterName:      location.ClusterName,
								InfobaseGUID:     location.InfobaseGUID,
								InfobaseName:     location.InfobaseName,
								FilesProcessed:   uint32(len(location.LgpFiles)),
								RecordsParsed:    uint64(totalRecords),
								ParsingTimeMs:    uint64(totalParsingTime.Milliseconds()),
								RecordsPerSecond: recordsPerSec,
								StartTime:        parsingStartTime,
								EndTime:          time.Now(),
								ErrorCount:       0,
							}
							if err := s.writer.WriteParserMetrics(ctx, metrics); err != nil {
								log.Error().Err(err).Msg("Failed to write parser metrics")
							} else {
								log.Info().
									Str("parser_type", "event_log").
									Uint32("files_processed", metrics.FilesProcessed).
									Uint64("records_parsed", metrics.RecordsParsed).
									Msg("Parser metrics written to ClickHouse (READ_ONLY mode)")
							}
						}
						return
					}
					// In live mode, wait a bit and continue
					log.Debug().Msg("End of stream, waiting for new data...")
					select {
					case <-ctx.Done():
						return
					case <-time.After(5 * time.Second):
						continue
					}
				}
				log.Error().Err(err).Msg("Failed to read event log record")
				time.Sleep(1 * time.Second)
				continue
			}

			// Save all parsed records to debug file (before deduplication)
			if s.debugFile != nil {
				s.debugMutex.Lock()
				encoder := json.NewEncoder(s.debugFile)
				if err := encoder.Encode(record); err != nil {
					log.Warn().Err(err).Msg("Failed to write record to debug file")
				} else {
					// Use atomic increment for thread safety
					newCount := atomic.AddInt64(&s.debugCount, 1)
					if newCount%50 == 0 {
						elapsed := time.Since(parsingStartTime)
						recordsPerSec := float64(newCount) / elapsed.Seconds()
						log.Info().
							Int64("debug_records", newCount).
							Dur("elapsed_time", elapsed).
							Float64("records_per_second", recordsPerSec).
							Msg("Saved records to debug file")
					}
				}
				s.debugMutex.Unlock()
			}

			// Write record immediately (writer handles batching internally)
			if !s.cfg.ReadOnly && s.writer != nil {
				writeErr := s.circuitBreaker.Execute(ctx, func() error {
					return s.writer.WriteEventLog(ctx, record)
				})

				if writeErr != nil {
					// Retry with exponential backoff
					retryErr := retry.Do(ctx, s.retryCfg, func() error {
						return s.circuitBreaker.Execute(ctx, func() error {
							return s.writer.WriteEventLog(ctx, record)
						})
					})

					if retryErr != nil {
						// All retries failed - add to dead letter queue
						atomic.AddInt64(&s.failedRecords, 1)
						metrics.RecordError("error", "writer")
						metrics.RecordProcessed("event_log", "failed")
						if s.dlq != nil {
							if dlqErr := s.dlq.AddEventLog(ctx, record, retryErr, s.retryCfg.MaxAttempts); dlqErr != nil {
								log.Error().
									Err(dlqErr).
									Msg("Failed to add record to dead letter queue")
							} else {
								metrics.RecordDLQ("event_log")
							}
						} else {
							log.Error().
								Err(retryErr).
								Msg("Failed to write event log record after retries (DLQ unavailable)")
						}
					} else {
						atomic.AddInt64(&s.successRecords, 1)
						metrics.RecordProcessed("event_log", "success")
						metrics.RecordWritten("event_log")
						log.Debug().Msg("Wrote event log record after retry")
					}
				} else {
					atomic.AddInt64(&s.successRecords, 1)
					metrics.RecordProcessed("event_log", "success")
					metrics.RecordWritten("event_log")
					log.Debug().Msg("Wrote event log record")
				}
			} else {
				// In READ_ONLY mode, log each record in detail for comparison
				batchCount++

				// Log each record with full details for comparison with 1C configurator
				log.Info().
					Str("event_time", record.EventTime.Format("02.01.2006 15:04:05")).
					Str("level", record.Level).
					Str("event", record.Event).
					Str("event_presentation", record.EventPresentation).
					Str("user_name", record.UserName).
					Str("computer", record.Computer).
					Str("application", record.ApplicationPresentation).
					Uint64("session_id", record.SessionID).
					Str("transaction_status", record.TransactionStatus).
					Str("comment", record.Comment).
					Str("metadata", record.MetadataPresentation).
					Str("data_presentation", record.DataPresentation).
					Str("cluster_guid", record.ClusterGUID).
					Str("infobase_guid", record.InfobaseGUID).
					Msg("Parsed event log record")

				// Also log summary every 100 records
				if batchCount >= 100 {
					log.Info().
						Int("total_count", batchCount).
						Str("cluster_guid", record.ClusterGUID).
						Str("infobase_guid", record.InfobaseGUID).
						Msg("Batch summary (READ_ONLY mode)")
					batchCount = 0
				}
			}
		}
	}
}

// createDirectReader creates a direct file parsing reader
func (s *ParserService) createDirectReader(location logreader.LogLocation, clusterName, infobaseName string) (logreader.EventLogReader, error) {
	// Create metrics callback if writer is available
	// Note: We use context.Background() because metrics are written asynchronously during file parsing
	// and we don't have access to the request context here
	// Metrics are written to parser_metrics table with parser_type='event_log'
	// Called both incrementally (every 100000 records) and at file completion
	var metricsCallback eventlog.FileMetricsCallback
	if s.writer != nil && !s.cfg.ReadOnly {
		metricsCallback = func(metrics *domain.ParserMetrics) error {
			// Incremental metrics should not force ClickHouse batches to flush:
			// final EOF/shutdown paths flush records, while metrics remain advisory.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := s.writer.WriteParserMetrics(ctx, metrics)
			if err != nil {
				log.Error().
					Err(err).
					Str("parser_type", metrics.ParserType).
					Uint32("files_processed", metrics.FilesProcessed).
					Uint64("records_parsed", metrics.RecordsParsed).
					Msg("Failed to write event_log parser metrics via callback")
			} else {
				log.Debug().
					Str("parser_type", metrics.ParserType).
					Uint32("files_processed", metrics.FilesProcessed).
					Uint64("records_parsed", metrics.RecordsParsed).
					Float64("records_per_second", metrics.RecordsPerSecond).
					Msg("Event_log parser metrics written via callback")
			}
			return err
		}
		log.Info().
			Str("cluster_guid", location.ClusterGUID).
			Str("infobase_guid", location.InfobaseGUID).
			Msg("Event_log parser metrics callback enabled")
	} else {
		log.Info().
			Bool("writer_nil", s.writer == nil).
			Bool("read_only", s.cfg.ReadOnly).
			Msg("Event_log parser metrics callback disabled")
	}

	// Create progress callback if writer is available
	// Progress is written to file_reading_progress table for monitoring
	var progressCallback eventlog.FileProgressCallback
	if s.writer != nil && !s.cfg.ReadOnly {
		progressCallback = func(progress *domain.FileReadingProgress) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := s.writer.WriteFileReadingProgress(ctx, progress)
			if err != nil {
				log.Warn().
					Err(err).
					Str("file", progress.FileName).
					Msg("Failed to write file reading progress")
			}
			return err
		}
	}

	// Create offset store adapter for event log
	var eventLogOffsetStore eventlog.EventLogOffsetStore
	if s.offsetStore != nil {
		// Try to cast to BoltDBStore which implements EventLogOffsetStore
		if boltStore, ok := s.offsetStore.(*offset.BoltDBStore); ok {
			eventLogOffsetStore = boltStore
		}
	}

	reader, err := eventlog.NewReaderWithMetricsAndProgress(location.BasePath, location.ClusterGUID, location.InfobaseGUID, clusterName, infobaseName, s.cfg.LogDirs, s.cfg.MaxWorkers, metricsCallback, progressCallback, eventLogOffsetStore, s.workerLimiter)
	if err != nil {
		return nil, err
	}
	if s.cfg.TailForPath(location.BasePath) {
		store, ok := s.offsetStore.(*offset.BoltDBStore)
		if !ok {
			return nil, fmt.Errorf("tail mode requires BoltDB offsets")
		}
		reader.SetTailBootstrap(func(ctx context.Context, paths []string) (bool, error) {
			current := location
			current.LgpFiles = paths
			return eventlog.InitializeTailLocation(ctx, store, current)
		})
	}
	return reader, nil
}

// scanTechLogDir scans a root tech log directory for cluster_guid/infobase_guid subdirectories
// Returns full paths to directories that should be monitored
func (s *ParserService) scanTechLogDir(rootDir string) ([]string, error) {
	var techLogDirs []string

	// Check if root directory exists
	if _, err := os.Stat(rootDir); os.IsNotExist(err) {
		return nil, fmt.Errorf("root directory does not exist: %s", rootDir)
	}

	// Read root directory
	clusterEntries, err := os.ReadDir(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read root directory: %w", err)
	}

	guidRegex := regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

	// Look for cluster_guid directories
	for _, clusterEntry := range clusterEntries {
		if !clusterEntry.IsDir() {
			continue
		}

		clusterName := strings.ToLower(clusterEntry.Name())
		if !guidRegex.MatchString(clusterName) {
			continue
		}

		clusterPath := filepath.Join(rootDir, clusterEntry.Name())

		// Read cluster directory for infobase_guid subdirectories
		infobaseEntries, err := os.ReadDir(clusterPath)
		if err != nil {
			log.Warn().Err(err).Str("cluster_path", clusterPath).Msg("Failed to read cluster directory")
			continue
		}

		// Look for infobase_guid directories
		for _, infobaseEntry := range infobaseEntries {
			if !infobaseEntry.IsDir() {
				continue
			}

			infobaseName := strings.ToLower(infobaseEntry.Name())
			if !guidRegex.MatchString(infobaseName) {
				continue
			}

			infobasePath := filepath.Join(clusterPath, infobaseEntry.Name())
			techLogDirs = append(techLogDirs, infobasePath)

			log.Debug().
				Str("cluster_guid", clusterEntry.Name()).
				Str("infobase_guid", infobaseEntry.Name()).
				Str("path", infobasePath).
				Msg("Found tech log directory")
		}
	}

	return techLogDirs, nil
}

// runTechLogTailer runs a tech log tailer for a directory
func (s *ParserService) runTechLogTailer(ctx context.Context, dir string) {
	log.Info().Str("dir", dir).Msg("Starting tech log tailer")

	// Extract cluster_guid and infobase_guid from directory path
	clusterGUID, infobaseGUID, err := techlog.ExtractGUIDsFromPath(dir)
	if err != nil {
		log.Warn().
			Err(err).
			Str("dir", dir).
			Msg("Failed to extract GUIDs from path, metrics will have empty GUIDs")
		clusterGUID = ""
		infobaseGUID = ""
	}

	// Get cluster_name and infobase_name from 1CV8Clst.lst
	// Use LogDirs from config as search paths (they contain srvinfo paths)
	var clusterName, infobaseName string
	if clusterGUID != "" && infobaseGUID != "" {
		clusterName, infobaseName, err = logreader.GetClusterAndInfobaseNames(clusterGUID, infobaseGUID, s.cfg.LogDirs)
		if err != nil {
			log.Debug().
				Err(err).
				Str("cluster_guid", clusterGUID).
				Str("infobase_guid", infobaseGUID).
				Msg("Failed to get cluster and infobase names, will use empty strings")
		}
		if clusterName != "" || infobaseName != "" {
			log.Info().
				Str("cluster_guid", clusterGUID).
				Str("cluster_name", clusterName).
				Str("infobase_guid", infobaseGUID).
				Str("infobase_name", infobaseName).
				Msg("Found cluster and infobase names for tech_log")
		}
	}

	// Auto-detect format: try logcfg.xml first, then fallback to first log file
	format, err := techlog.DetectFormatFromDirectory(dir, s.cfg.TechLogConfigDir)
	if err != nil {
		log.Warn().
			Err(err).
			Str("dir", dir).
			Msg("Failed to detect format, defaulting to text")
		format = "text"
	}

	isJSON := format == "json"
	log.Info().
		Str("dir", dir).
		Str("format", format).
		Bool("isJSON", isJSON).
		Msg("Detected tech log format")

	// Metrics tracking
	startTime := time.Now()
	var recordsParsed uint64 = 0
	var filesProcessed uint32 = 0
	var filesProcessedMutex sync.Mutex // Protect filesProcessed counter

	// Create progress callback if writer is available
	// Progress is written to file_reading_progress table for monitoring
	var progressCallback techlog.FileProgressCallback
	if s.writer != nil && !s.cfg.ReadOnly {
		progressCallback = func(progress *domain.FileReadingProgress) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			//++agent TASK-225 [04.11.2026 16:45:00]
			// CH принимает префикс до persistent offset; progress остаётся advisory.
			if err := s.writer.Flush(ctx); err != nil {
				return err
			}
			//++agent TASK-225
			err := s.writer.WriteFileReadingProgress(ctx, progress)
			if err != nil {
				log.Warn().
					Err(err).
					Str("file", progress.FileName).
					Msg("Failed to write file reading progress")
			}
			return nil
		}
	}

	// Create metrics callback if writer is available
	// Metrics are written to parser_metrics table for each file separately
	var metricsCallback techlog.FileMetricsCallback
	if s.writer != nil && !s.cfg.ReadOnly {
		metricsCallback = func(metrics *domain.ParserMetrics) error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := s.writer.WriteParserMetrics(ctx, metrics)
			if err != nil {
				log.Warn().
					Err(err).
					Str("file", metrics.FilePath).
					Msg("Failed to write file parser metrics")
			}
			return err
		}
	}

	tailer := techlog.NewTailer(dir, isJSON, s.offsetStore, s.cfg.MaxWorkers, progressCallback, metricsCallback, clusterGUID, infobaseGUID, clusterName, infobaseName, s.cfg.LogDirs, s.workerLimiter)

	// Set callback to flush pending batches and update files count after historical files processing completes
	tailer.SetHistoricalCompleteCallback(func(filesCount int) {
		// Update files processed counter
		filesProcessedMutex.Lock()
		filesProcessed = uint32(filesCount)
		currentRecords := recordsParsed
		filesProcessedMutex.Unlock()

		log.Info().
			Int("files_count", filesCount).
			Uint64("records_parsed", currentRecords).
			Msg("Updated files processed count from historical processing")

		if s.writer != nil {
			// Flush pending batches first
			if err := s.writer.Flush(ctx); err != nil {
				log.Error().Err(err).Msg("Failed to flush tech log batches after historical processing")
			} else {
				log.Info().Msg("Flushed pending tech log batches after historical processing")
			}

			// Note: Parser metrics are now written per-file in processFile callback
			// No need to write aggregate metrics here - each file has its own metrics record
			log.Info().
				Int("files_count", filesCount).
				Uint64("records_parsed", currentRecords).
				Msg("Historical files processing completed - metrics written per-file")
		}
	})

	handler := func(record *domain.TechLogRecord) error {
		// Note: cluster_guid and infobase_guid are already extracted from path in tailer.go
		// and added to record before calling this handler

		// Increment records counter
		recordsParsed++

		// Write to ClickHouse
		if s.writer != nil {
			if err := s.writer.WriteTechLog(ctx, record); err != nil {
				log.Error().Err(err).Msg("Failed to write tech log record")
				return err
			}
		}

		return nil
	}

	// Start tailer in goroutine to allow metrics collection
	done := make(chan error, 1)
	go func() {
		done <- tailer.Start(ctx, handler)
	}()

	// Periodically write metrics (every 5 minutes)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	// Write metrics on exit
	defer func() {
		endTime := time.Now()
		totalTime := endTime.Sub(startTime)
		recordsPerSec := float64(recordsParsed) / totalTime.Seconds()

		// Get final files count (thread-safe)
		filesProcessedMutex.Lock()
		finalFilesCount := filesProcessed
		filesProcessedMutex.Unlock()

		// Note: Parser metrics are now written per-file in processFile callback
		// No need to write aggregate metrics here - each file has its own metrics record
		log.Info().
			Uint32("files", finalFilesCount).
			Uint64("records", recordsParsed).
			Dur("time", totalTime).
			Float64("records_per_sec", recordsPerSec).
			Msg("Tech log parsing completed - metrics written per-file")
	}()

	// Wait for tailer or ticker
	for {
		select {
		case <-ctx.Done():
			//++agent TASK-225 [04.11.2026 16:45:00]
			// Вложенный reader завершает checkpoint до закрытия writer/store.
			<-done
			//++agent TASK-225
			return
		case err := <-done:
			if err != nil {
				log.Error().Err(err).Str("dir", dir).Msg("Tech log tailer error")
			}
			return
		case <-ticker.C:
			// Note: Parser metrics are now written per-file in processFile callback
			// No need to write periodic aggregate metrics - each file has its own metrics record
			currentTime := time.Now()
			elapsed := currentTime.Sub(startTime)
			recordsPerSec := float64(recordsParsed) / elapsed.Seconds()

			// Get current files count (thread-safe)
			filesProcessedMutex.Lock()
			currentFilesCount := filesProcessed
			filesProcessedMutex.Unlock()

			log.Info().
				Uint32("files", currentFilesCount).
				Uint64("records", recordsParsed).
				Dur("elapsed", elapsed).
				Float64("records_per_sec", recordsPerSec).
				Msg("Tech log parsing progress - metrics written per-file")
		}
	}
}

// ++agent TASK-225 [04.11.2026 16:45:00]
// Discovery читает лишь два UUID-уровня; содержимое файлов принадлежит одному tailer на путь.
func (s *ParserService) discoverTechLogTailers(ctx context.Context, interval time.Duration, run func(context.Context, string)) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	var cm *mapping.ClusterMap
	if s.cfg.ClusterMapPath != "" {
		var err error
		cm, err = mapping.LoadClusterMap(s.cfg.ClusterMapPath)
		if err != nil {
			log.Error().Msg("Tech log discovery source mapping unavailable")
			return
		}
		if len(cm.Targets) > 0 {
			if _, err = mapping.NewSourceRegistry(cm, s.cfg.SourcesFile, s.cfg.TechLogConfigDir, s.cfg.TechLogDirs); err != nil {
				log.Error().Msg("Tech log discovery source binding unavailable")
				return
			}
		}
	}
	allowed := func(root, path string) bool {
		if cm == nil || len(cm.Targets) == 0 {
			return true
		}
		cl, ib, err := techlog.ExtractGUIDsFromPath(path)
		if err != nil || cm.GetClusterGUIDForInfobase(ib) != cl {
			return false
		}
		for _, target := range cm.Targets {
			if filepath.Clean(target.ParserTechlogRoot) != filepath.Clean(root) {
				continue
			}
			for _, allowedCluster := range target.Clusters {
				if allowedCluster == cl {
					return true
				}
			}
		}
		return false
	}
	active := make(map[string]struct{})
	finished := make(chan string)
	var workers sync.WaitGroup
	discover := func() {
		for _, root := range s.cfg.TechLogDirs {
			dirs, err := s.scanTechLogDir(root)
			if err != nil {
				log.Warn().Msg("Tech log root discovery unavailable")
				continue
			}
			for _, dir := range dirs {
				if ctx.Err() != nil {
					return
				}
				if !allowed(root, dir) {
					continue
				}
				// Root aliases не должны запускать два reader на один UUID-каталог.
				real, err := filepath.EvalSymlinks(dir)
				if err != nil {
					continue
				}
				key, err := filepath.Abs(real)
				if err != nil {
					continue
				}
				if _, exists := active[key]; exists {
					continue
				}
				active[key] = struct{}{}
				workers.Add(1)
				go func(path string) {
					defer workers.Done()
					run(ctx, path)
					select {
					case finished <- path:
					case <-ctx.Done():
					}
				}(key)
			}
		}
	}
	discover()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			workers.Wait()
			return
		case path := <-finished:
			delete(active, path)
		case <-ticker.C:
			discover()
		}
	}
}

//++agent TASK-225
