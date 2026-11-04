package techlog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SteelMorgan/1c-log-checker/internal/domain"
	"github.com/SteelMorgan/1c-log-checker/internal/logreader"
	"github.com/SteelMorgan/1c-log-checker/internal/offset"
	"github.com/SteelMorgan/1c-log-checker/internal/workerlimit"
	"github.com/rs/zerolog/log"
)

// TechLogOffsetStore is an interface for techlog-specific offset operations
type TechLogOffsetStore interface {
	GetTechLogOffset(ctx context.Context, filePath string) (*offset.TechLogOffset, error)
	SaveTechLogOffset(ctx context.Context, offset *offset.TechLogOffset) error
}

// FileProgressCallback is called when file reading progress is updated
// Progress is written to file_reading_progress table for monitoring
type FileProgressCallback func(progress *domain.FileReadingProgress) error

// FileMetricsCallback is called when a file processing is complete
// Metrics are written to parser_metrics table for each file separately
type FileMetricsCallback func(metrics *domain.ParserMetrics) error

type namesCacheKey struct {
	clusterGUID  string
	infobaseGUID string
}

type cachedNames struct {
	clusterName  string
	infobaseName string
}

// Tailer tails tech log files with support for rotation and compression
type Tailer struct {
	dirPath          string
	isJSON           bool
	offsetStore      TechLogOffsetStore
	currentFile      *os.File
	reader           io.Reader
	scanner          *bufio.Scanner
	lastInode        uint64
	lastSize         int64
	currentOffset    *offset.TechLogOffset
	lineCount        int64
	batchSize        int  // Number of records before saving offset
	historyProcessed bool // Flag to track if historical files have been processed
	stopCh           chan struct{}
	//++agent TASK-225 [04.11.2026 16:40:00]
	streamMu          sync.Mutex
	files             map[string]*pendingTechLogFile
	lastFileDiscovery time.Time
	fileCursor        int
	//++agent TASK-225
	onHistoricalComplete func(filesCount int) // Callback called after historical files processing completes, receives files count
	maxWorkers           int                  // Max parallel workers for historical file processing
	workerLimiter        *workerlimit.Limiter // Global limiter across all tailers/readers (optional)
	progressCallback     FileProgressCallback // Optional callback for file reading progress
	metricsCallback      FileMetricsCallback  // Optional callback for file metrics (called after each file is processed)
	clusterGUID          string
	infobaseGUID         string
	clusterName          string
	infobaseName         string
	searchDirs           []string // Directories to search for 1CV8Clst.lst to get cluster/infobase names
	namesCache           map[namesCacheKey]cachedNames
	namesCacheMu         sync.RWMutex
}

// NewTailer creates a new tech log tailer
func NewTailer(dirPath string, isJSON bool, offsetStore offset.OffsetStore, maxWorkers int, progressCallback FileProgressCallback, metricsCallback FileMetricsCallback, clusterGUID, infobaseGUID, clusterName, infobaseName string, searchDirs []string, workerLimiter *workerlimit.Limiter) *Tailer {
	var techLogStore TechLogOffsetStore
	// Try to cast to BoltDBStore which implements TechLogOffsetStore
	if boltStore, ok := offsetStore.(*offset.BoltDBStore); ok {
		techLogStore = boltStore
	}

	if maxWorkers <= 0 {
		maxWorkers = 4 // Default
	}

	return &Tailer{
		dirPath:          dirPath,
		isJSON:           isJSON,
		offsetStore:      techLogStore,
		batchSize:        500, // Save offset every 500 records
		stopCh:           make(chan struct{}),
		maxWorkers:       maxWorkers,
		workerLimiter:    workerLimiter,
		progressCallback: progressCallback,
		metricsCallback:  metricsCallback,
		clusterGUID:      clusterGUID,
		infobaseGUID:     infobaseGUID,
		clusterName:      clusterName,
		infobaseName:     infobaseName,
		searchDirs:       searchDirs,
		namesCache:       make(map[namesCacheKey]cachedNames),
	}
}

// SetHistoricalCompleteCallback sets a callback to be called when historical files processing completes
// The callback receives the number of files that were processed
func (t *Tailer) SetHistoricalCompleteCallback(callback func(filesCount int)) {
	t.onHistoricalComplete = callback
}

// getNamesByGUID gets cluster and infobase names by GUIDs
// Returns names from 1CV8Clst.lst if found, otherwise returns fallback names from struct
func (t *Tailer) getNamesByGUID(clusterGUID, infobaseGUID string) (clusterName, infobaseName string) {
	key := namesCacheKey{clusterGUID: clusterGUID, infobaseGUID: infobaseGUID}
	if names, ok := t.getCachedNames(key); ok {
		return names.clusterName, names.infobaseName
	}

	// If GUIDs are empty, use fallback from struct
	if clusterGUID == "" || infobaseGUID == "" {
		log.Info().
			Str("cluster_guid", clusterGUID).
			Str("infobase_guid", infobaseGUID).
			Msg("GUIDs are empty, using fallback names from struct")
		t.cacheNames(key, t.clusterName, t.infobaseName)
		return t.clusterName, t.infobaseName
	}

	// Try to get names from 1CV8Clst.lst
	if len(t.searchDirs) == 0 {
		log.Info().
			Str("cluster_guid", clusterGUID).
			Str("infobase_guid", infobaseGUID).
			Msg("searchDirs is empty, using fallback names from struct")
		t.cacheNames(key, t.clusterName, t.infobaseName)
		return t.clusterName, t.infobaseName
	}

	foundClusterName, foundInfobaseName, err := logreader.GetClusterAndInfobaseNames(clusterGUID, infobaseGUID, t.searchDirs)
	if err != nil {
		log.Info().
			Err(err).
			Str("cluster_guid", clusterGUID).
			Str("infobase_guid", infobaseGUID).
			Strs("search_dirs", t.searchDirs).
			Msg("Failed to get names from 1CV8Clst.lst, using fallback")
		t.cacheNames(key, t.clusterName, t.infobaseName)
		return t.clusterName, t.infobaseName
	}

	// If at least one name was found, use them (even if one is empty)
	if foundClusterName != "" || foundInfobaseName != "" {
		log.Info().
			Str("cluster_guid", clusterGUID).
			Str("cluster_name", foundClusterName).
			Str("infobase_guid", infobaseGUID).
			Str("infobase_name", foundInfobaseName).
			Msg("Found names from 1CV8Clst.lst")
		t.cacheNames(key, foundClusterName, foundInfobaseName)
		return foundClusterName, foundInfobaseName
	}

	// Both names are empty from 1CV8Clst.lst
	// Use fallback only if it's not empty (was set during tailer creation)
	if t.clusterName != "" || t.infobaseName != "" {
		log.Info().
			Str("cluster_guid", clusterGUID).
			Str("infobase_guid", infobaseGUID).
			Str("fallback_cluster_name", t.clusterName).
			Str("fallback_infobase_name", t.infobaseName).
			Msg("Names not found in 1CV8Clst.lst, using fallback names from struct")
		t.cacheNames(key, t.clusterName, t.infobaseName)
		return t.clusterName, t.infobaseName
	}

	// Both names are empty - log warning
	log.Warn().
		Str("cluster_guid", clusterGUID).
		Str("infobase_guid", infobaseGUID).
		Strs("search_dirs", t.searchDirs).
		Msg("Names not found in 1CV8Clst.lst and fallback is also empty - cluster and infobase names will be empty")
	t.cacheNames(key, "", "")
	return "", ""
}

func (t *Tailer) getCachedNames(key namesCacheKey) (cachedNames, bool) {
	t.namesCacheMu.RLock()
	defer t.namesCacheMu.RUnlock()
	names, ok := t.namesCache[key]
	return names, ok
}

func (t *Tailer) cacheNames(key namesCacheKey, clusterName, infobaseName string) {
	t.namesCacheMu.Lock()
	defer t.namesCacheMu.Unlock()
	t.namesCache[key] = cachedNames{
		clusterName:  clusterName,
		infobaseName: infobaseName,
	}
}

// Start starts tailing the tech log directory
func (t *Tailer) Start(ctx context.Context, handler func(*domain.TechLogRecord) error) error {
	log.Info().
		Str("dir", t.dirPath).
		Bool("json", t.isJSON).
		Msg("Starting tech log tailer")

	// Process historical files first (only once)
	if !t.historyProcessed {
		if err := t.processHistoricalFiles(ctx, handler); err != nil {
			log.Warn().Err(err).Msg("Error processing historical files, continuing with live tailing")
		}
		t.historyProcessed = true

		// Call completion callback if set
		// Note: We can't get exact count here, so we'll call it from processHistoricalFiles
		// where we know the actual count
	}

	//++agent TASK-225 [04.11.2026 16:40:00]
	defer t.checkpointPendingFiles()
	//++agent TASK-225
	// Switch to live tailing mode
	ticker := time.NewTicker(500 * time.Millisecond) // Poll every 500ms for <1s latency
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.stopCh:
			return nil
		case <-ticker.C:
			if err := t.processNewRecords(ctx, handler); err != nil {
				log.Warn().Err(err).Msg("Error processing tech log records")
				// Don't return error, continue tailing
			}
		}
	}
}

// Stop stops the tailer
func (t *Tailer) Stop() error {
	close(t.stopCh)
	if t.currentFile != nil {
		return t.currentFile.Close()
	}
	return nil
}

// processNewRecords processes new records from the latest log file
// **agent TASK-225 [04.11.2026 16:40:00]
// Прежний latest-only reader сохранён; рабочий путь использует все файлы и точные checkpoints.
func (t *Tailer) processNewRecordsPrevious(ctx context.Context, handler func(*domain.TechLogRecord) error) error {
	// Find the latest log file
	latestFile, err := t.findLatestLogFile()
	if err != nil {
		return fmt.Errorf("failed to find latest log file: %w", err)
	}

	if latestFile == "" {
		return nil // No log files yet
	}

	// Check if file rotated (different inode or size decreased)
	stat, err := os.Stat(latestFile)
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}

	// Get inode (simplified - use ModTime as proxy on Windows)
	currentInode := uint64(stat.ModTime().Unix())
	currentSize := stat.Size()

	// If file rotated, close current and open new
	if t.currentFile != nil && (currentInode != t.lastInode || currentSize < t.lastSize) {
		log.Info().
			Str("old_file", t.currentFile.Name()).
			Str("new_file", latestFile).
			Msg("Log file rotated, reopening")

		t.currentFile.Close()
		t.currentFile = nil
	}

	// Open file if needed
	if t.currentFile == nil {
		if err := t.openFile(latestFile); err != nil {
			return err
		}
		t.lastInode = currentInode

		// Try to load offset from storage
		if t.offsetStore != nil {
			if storedOffset, err := t.offsetStore.GetTechLogOffset(ctx, latestFile); err == nil && storedOffset != nil {
				// Check if file size is still valid (file might have been rotated)
				if storedOffset.OffsetBytes <= currentSize {
					// Seek to saved offset
					if _, err := t.currentFile.Seek(storedOffset.OffsetBytes, io.SeekStart); err == nil {
						t.lastSize = storedOffset.OffsetBytes
						t.currentOffset = storedOffset
						t.lineCount = storedOffset.LastLine
						log.Info().
							Str("file", latestFile).
							Int64("offset_bytes", storedOffset.OffsetBytes).
							Int64("last_line", storedOffset.LastLine).
							Msg("Resumed from saved offset")
					} else {
						log.Warn().Err(err).Msg("Failed to seek to saved offset, starting from beginning")
						t.lastSize = 0
					}
				} else {
					log.Info().
						Str("file", latestFile).
						Int64("saved_offset", storedOffset.OffsetBytes).
						Int64("file_size", currentSize).
						Msg("File size changed, starting from beginning")
					t.lastSize = 0
				}
			} else {
				t.lastSize = 0 // Start from beginning
			}
		} else {
			t.lastSize = 0 // Start from beginning
		}
	}

	// Extract cluster_guid and infobase_guid from file path
	clusterGUID, infobaseGUID, err := ExtractGUIDsFromPath(latestFile)
	if err != nil {
		log.Warn().
			Err(err).
			Str("file", latestFile).
			Msg("Failed to extract GUIDs from path, records will have empty GUIDs")
		// Continue processing but GUIDs will be empty
		clusterGUID = ""
		infobaseGUID = ""
	} else {
		log.Debug().
			Str("file", latestFile).
			Str("cluster_guid", clusterGUID).
			Str("infobase_guid", infobaseGUID).
			Msg("Extracted GUIDs from file path")
	}

	// Extract timestamp from filename (for hierarchical text format)
	// For JSON format, timestamp is already in the data, so this is only used for text format
	fileTimestamp, err := ExtractTimestampFromFilename(latestFile)
	if err != nil {
		// If we can't extract timestamp from filename, use current time as fallback
		// This is OK for plain text format (has full timestamp) but not ideal for hierarchical
		log.Debug().
			Err(err).
			Str("file", latestFile).
			Msg("Failed to extract timestamp from filename, using current time as fallback")
		fileTimestamp = time.Now()
	}

	// Read new lines
	linesReadThisCycle := int64(0)
	lastRecordTimestamp := time.Now()
	for t.scanner.Scan() {
		line := t.scanner.Text()
		t.lineCount++
		linesReadThisCycle++

		// Parse the line
		var record *domain.TechLogRecord
		var parseErr error

		if t.isJSON {
			record, parseErr = ParseJSONLine(line)
		} else {
			record, parseErr = ParseTextLine(line, fileTimestamp)
		}

		if parseErr != nil {
			log.Warn().
				Err(parseErr).
				Str("line", line[:min(len(line), 100)]).
				Msg("Failed to parse tech log line, skipping")
			continue
		}
		lastRecordTimestamp = record.Timestamp

		// Add cluster_guid, infobase_guid and their names to record
		record.ClusterGUID = clusterGUID
		record.InfobaseGUID = infobaseGUID
		// Get names from 1CV8Clst.lst
		record.ClusterName, record.InfobaseName = t.getNamesByGUID(clusterGUID, infobaseGUID)

		// Call handler
		if err := handler(record); err != nil {
			log.Error().
				Err(err).
				Msg("Handler failed")
			// Continue processing
		}

		// Save offset after each batch (every batchSize records)
		if t.offsetStore != nil && t.lineCount%int64(t.batchSize) == 0 {
			if err := t.saveOffset(ctx, latestFile, currentSize, record.Timestamp); err != nil {
				log.Warn().Err(err).Msg("Failed to save offset")
			}
		}
	}

	if err := t.scanner.Err(); err != nil {
		return fmt.Errorf("scanner error: %w", err)
	}

	// Save offset at the end only when the reader consumed new data. Without this
	// guard live tailing wrote the same offset/progress every 500ms while idle.
	if t.offsetStore != nil && linesReadThisCycle > 0 {
		if err := t.saveOffset(ctx, latestFile, currentSize, lastRecordTimestamp); err != nil {
			log.Warn().Err(err).Msg("Failed to save offset at end of cycle")
		}
	}

	t.lastSize = currentSize
	return nil
}

// findLatestLogFile finds the most recent .log file in the directory
func (t *Tailer) findLatestLogFile() (string, error) {
	files, err := t.findAllLogFiles()
	if err != nil {
		return "", err
	}

	if len(files) == 0 {
		return "", nil
	}

	// Return the last file (most recent)
	return files[len(files)-1], nil
}

// findAllLogFiles finds all .log files in the directory (recursively) and sorts them by timestamp
// Returns files sorted chronologically (oldest first)
func (t *Tailer) findAllLogFiles() ([]string, error) {
	var files []fileWithTimestamp

	// Walk directory tree recursively
	err := filepath.WalkDir(t.dirPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			// Log error but continue walking
			log.Warn().Err(err).Str("path", path).Msg("Error accessing path")
			return nil
		}

		// Skip directories
		if d.IsDir() {
			return nil
		}

		// Only process .log files
		if !strings.HasSuffix(path, ".log") {
			return nil
		}

		// Skip .zip files
		if strings.HasSuffix(path, ".zip") {
			return nil
		}

		// Try to extract timestamp from filename
		timestamp, err := ExtractTimestampFromFilename(path)
		if err != nil {
			// If we can't extract timestamp, use modification time as fallback
			info, err := d.Info()
			if err != nil {
				log.Warn().Err(err).Str("file", path).Msg("Failed to get file info")
				return nil
			}
			timestamp = info.ModTime()
		}

		files = append(files, fileWithTimestamp{
			Path:      path,
			Timestamp: timestamp,
		})

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to walk directory: %w", err)
	}

	// Sort by timestamp (oldest first)
	sort.Slice(files, func(i, j int) bool {
		return files[i].Timestamp.Before(files[j].Timestamp)
	})

	// Extract just the paths
	result := make([]string, len(files))
	for i, f := range files {
		result[i] = f.Path
	}

	return result, nil
}

// fileWithTimestamp represents a log file with its timestamp
type fileWithTimestamp struct {
	Path      string
	Timestamp time.Time
}

// processHistoricalFiles processes all historical log files with parallel workers
// **agent TASK-225 [04.11.2026 16:40:00]
// Прежний исторический pool не запускается параллельно новому последовательному reader.
func (t *Tailer) processHistoricalFilesPrevious(ctx context.Context, handler func(*domain.TechLogRecord) error) error {
	log.Info().Str("dir", t.dirPath).Msg("Processing historical log files")

	files, err := t.findAllLogFiles()
	if err != nil {
		return fmt.Errorf("failed to find log files: %w", err)
	}

	if len(files) == 0 {
		log.Info().Str("dir", t.dirPath).Msg("No historical files found")
		// Call callback with 0 files if set
		if t.onHistoricalComplete != nil {
			t.onHistoricalComplete(0)
		}
		return nil
	}

	log.Info().
		Str("dir", t.dirPath).
		Int("files_count", len(files)).
		Int("max_workers", t.maxWorkers).
		Msg("Found historical files to process")

	// Create channels for work distribution
	fileChan := make(chan string, len(files))
	errChan := make(chan error, len(files))
	doneChan := make(chan struct{})

	// Start worker pool
	var wg sync.WaitGroup
	for w := 0; w < t.maxWorkers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for filePath := range fileChan {
				select {
				case <-ctx.Done():
					return
				case <-t.stopCh:
					return
				default:
				}

				log.Debug().
					Str("file", filePath).
					Int("worker", workerID).
					Msg("Worker processing file")

				acquired := false
				if t.workerLimiter != nil {
					if err := t.workerLimiter.Acquire(ctx); err != nil {
						log.Warn().Err(err).Msg("Worker limiter cancelled, stopping worker")
						return
					}
					acquired = true
				}

				if err := t.processFile(ctx, filePath, handler); err != nil {
					log.Warn().
						Err(err).
						Str("file", filePath).
						Int("worker", workerID).
						Msg("Failed to process file")
					errChan <- err
				}
				if acquired {
					t.workerLimiter.Release()
				}
			}
		}(w)
	}

	// Send files to workers
	go func() {
		for i, file := range files {
			select {
			case <-ctx.Done():
				close(fileChan)
				return
			case <-t.stopCh:
				close(fileChan)
				return
			case fileChan <- file:
				log.Info().
					Str("file", file).
					Int("file_num", i+1).
					Int("total_files", len(files)).
					Msg("Queued file for processing")
			}
		}
		close(fileChan)
	}()

	// Wait for all workers to finish
	go func() {
		wg.Wait()
		close(doneChan)
	}()

	// Collect errors
	var errors []error
	errCollector := func() {
		for err := range errChan {
			errors = append(errors, err)
		}
	}
	go errCollector()

	// Wait for completion or context cancellation
	select {
	case <-doneChan:
		close(errChan)
		// Give error collector time to finish
		time.Sleep(100 * time.Millisecond)
	case <-ctx.Done():
		return ctx.Err()
	case <-t.stopCh:
		return nil
	}

	log.Info().
		Str("dir", t.dirPath).
		Int("files_processed", len(files)).
		Int("errors", len(errors)).
		Msg("Finished processing historical files")

	// Call completion callback with files count if set
	if t.onHistoricalComplete != nil {
		log.Debug().
			Int("files_count", len(files)).
			Msg("Calling historical processing completion callback")
		t.onHistoricalComplete(len(files))
	}

	if len(errors) > 0 {
		return fmt.Errorf("encountered %d errors during processing", len(errors))
	}

	return nil
}

// processFile processes a single log file from start to end (or from offset if exists)
func (t *Tailer) processFile(ctx context.Context, filePath string, handler func(*domain.TechLogRecord) error) error {
	// Measure file reading time
	fileStartTime := time.Now()

	// Open file
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	// Check if file is compressed
	var reader io.Reader = file
	if strings.HasSuffix(filePath, ".gz") || strings.HasSuffix(filePath, ".zip") {
		gzReader, err := gzip.NewReader(file)
		if err != nil {
			return fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer gzReader.Close()
		reader = gzReader
	}

	// Check for saved offset
	var startOffset int64 = 0
	var lineCount int64 = 0
	if t.offsetStore != nil {
		if storedOffset, err := t.offsetStore.GetTechLogOffset(ctx, filePath); err == nil && storedOffset != nil {
			stat, err := os.Stat(filePath)
			if err == nil && storedOffset.OffsetBytes <= stat.Size() {
				startOffset = storedOffset.OffsetBytes
				lineCount = storedOffset.LastLine
				log.Debug().
					Str("file", filePath).
					Int64("offset", startOffset).
					Int64("line_count", lineCount).
					Msg("Resuming from saved offset")
			}
		}
	}

	// Seek to start offset
	if startOffset > 0 {
		if _, err := file.Seek(startOffset, io.SeekStart); err != nil {
			log.Warn().Err(err).Msg("Failed to seek to offset, starting from beginning")
			startOffset = 0
		}
	}

	// Create scanner
	scanner := bufio.NewScanner(reader)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 1024*1024) // 1MB max line

	// Extract cluster_guid and infobase_guid from file path
	clusterGUID, infobaseGUID, err := ExtractGUIDsFromPath(filePath)
	if err != nil {
		log.Warn().
			Err(err).
			Str("file", filePath).
			Msg("Failed to extract GUIDs from path")
		clusterGUID = ""
		infobaseGUID = ""
	}

	// Extract timestamp from filename
	fileTimestamp, err := ExtractTimestampFromFilename(filePath)
	if err != nil {
		log.Debug().
			Err(err).
			Str("file", filePath).
			Msg("Failed to extract timestamp from filename, using current time")
		fileTimestamp = time.Now()
	}

	// Process lines
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.stopCh:
			return nil
		default:
		}

		line := scanner.Text()
		lineCount++

		// Parse the line
		var record *domain.TechLogRecord
		var parseErr error

		if t.isJSON {
			record, parseErr = ParseJSONLine(line)
		} else {
			record, parseErr = ParseTextLine(line, fileTimestamp)
		}

		if parseErr != nil {
			log.Warn().
				Err(parseErr).
				Str("line", line[:min(len(line), 100)]).
				Msg("Failed to parse tech log line, skipping")
			continue
		}

		// Add cluster_guid, infobase_guid and their names to record
		record.ClusterGUID = clusterGUID
		record.InfobaseGUID = infobaseGUID
		// Get names from 1CV8Clst.lst
		record.ClusterName, record.InfobaseName = t.getNamesByGUID(clusterGUID, infobaseGUID)

		// Call handler
		if err := handler(record); err != nil {
			log.Error().
				Err(err).
				Msg("Handler failed")
			// Continue processing
		}

		// Save offset after each batch
		if t.offsetStore != nil && lineCount%int64(t.batchSize) == 0 {
			currentPos, _ := file.Seek(0, io.SeekCurrent)
			offset := &offset.TechLogOffset{
				FilePath:      filePath,
				OffsetBytes:   currentPos,
				LastTimestamp: record.Timestamp,
				LastLine:      lineCount,
			}
			if err := t.offsetStore.SaveTechLogOffset(ctx, offset); err != nil {
				log.Warn().Err(err).Msg("Failed to save offset")
			} else {
				// Write progress to ClickHouse if callback is provided
				if t.progressCallback != nil {
					stat, err := os.Stat(filePath)
					fileSize := int64(0)
					if err == nil {
						fileSize = stat.Size()
					}
					// Use GUIDs extracted from file path (more accurate), fallback to struct fields if extraction failed
					progressClusterGUID := clusterGUID
					progressInfobaseGUID := infobaseGUID
					if progressClusterGUID == "" {
						progressClusterGUID = t.clusterGUID
					}
					if progressInfobaseGUID == "" {
						progressInfobaseGUID = t.infobaseGUID
					}
					// Get names by extracted GUIDs (more accurate than struct names)
					progressClusterName, progressInfobaseName := t.getNamesByGUID(progressClusterGUID, progressInfobaseGUID)
					progress := &domain.FileReadingProgress{
						Timestamp:     time.Now(),
						ParserType:    "tech_log",
						ClusterGUID:   progressClusterGUID,
						ClusterName:   progressClusterName,
						InfobaseGUID:  progressInfobaseGUID,
						InfobaseName:  progressInfobaseName,
						FilePath:      filePath,
						FileName:      filepath.Base(filePath),
						FileSizeBytes: uint64(fileSize),
						OffsetBytes:   uint64(currentPos),
						RecordsParsed: uint64(lineCount),
						LastTimestamp: record.Timestamp,
					}
					if err := t.progressCallback(progress); err != nil {
						log.Warn().Err(err).Str("file", filePath).Msg("Failed to write file reading progress")
					}
				}
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scanner error: %w", err)
	}

	// Calculate file reading time
	fileEndTime := time.Now()
	fileReadingDuration := fileEndTime.Sub(fileStartTime)

	// Save final offset
	if t.offsetStore != nil {
		stat, err := os.Stat(filePath)
		if err == nil {
			fileSize := stat.Size()
			offset := &offset.TechLogOffset{
				FilePath:      filePath,
				OffsetBytes:   fileSize,
				LastTimestamp: time.Now(),
				LastLine:      lineCount,
			}
			if err := t.offsetStore.SaveTechLogOffset(ctx, offset); err != nil {
				log.Warn().Err(err).Msg("Failed to save final offset")
			} else {
				// Write progress to ClickHouse if callback is provided
				if t.progressCallback != nil {
					// Use GUIDs extracted from file path (more accurate), fallback to struct fields if extraction failed
					progressClusterGUID := clusterGUID
					progressInfobaseGUID := infobaseGUID
					if progressClusterGUID == "" {
						progressClusterGUID = t.clusterGUID
					}
					if progressInfobaseGUID == "" {
						progressInfobaseGUID = t.infobaseGUID
					}
					// Get names by extracted GUIDs (more accurate than struct names)
					progressClusterName, progressInfobaseName := t.getNamesByGUID(progressClusterGUID, progressInfobaseGUID)
					progress := &domain.FileReadingProgress{
						Timestamp:     time.Now(),
						ParserType:    "tech_log",
						ClusterGUID:   progressClusterGUID,
						ClusterName:   progressClusterName,
						InfobaseGUID:  progressInfobaseGUID,
						InfobaseName:  progressInfobaseName,
						FilePath:      filePath,
						FileName:      filepath.Base(filePath),
						FileSizeBytes: uint64(fileSize),
						OffsetBytes:   uint64(fileSize),
						RecordsParsed: uint64(lineCount),
						LastTimestamp: time.Now(),
					}
					if err := t.progressCallback(progress); err != nil {
						log.Warn().Err(err).Str("file", filePath).Msg("Failed to write file reading progress")
					}
				}
			}
		}
	}

	// Write parser metrics for this file if callback is provided
	if t.metricsCallback != nil && lineCount > 0 {
		recordsPerSec := float64(lineCount) / fileReadingDuration.Seconds()
		// Use GUIDs extracted from file path (more accurate), fallback to struct fields if extraction failed
		metricsClusterGUID := clusterGUID
		metricsInfobaseGUID := infobaseGUID
		if metricsClusterGUID == "" {
			metricsClusterGUID = t.clusterGUID
		}
		if metricsInfobaseGUID == "" {
			metricsInfobaseGUID = t.infobaseGUID
		}
		// Get names by extracted GUIDs (more accurate than struct names)
		metricsClusterName, metricsInfobaseName := t.getNamesByGUID(metricsClusterGUID, metricsInfobaseGUID)
		metrics := &domain.ParserMetrics{
			Timestamp:           time.Now(),
			ParserType:          "tech_log",
			ClusterGUID:         metricsClusterGUID,
			ClusterName:         metricsClusterName,
			InfobaseGUID:        metricsInfobaseGUID,
			InfobaseName:        metricsInfobaseName,
			FilePath:            filePath, // Use actual file path, not directory
			FileName:            filepath.Base(filePath),
			FilesProcessed:      1, // One file per metrics record
			RecordsParsed:       uint64(lineCount),
			ParsingTimeMs:       uint64(fileReadingDuration.Milliseconds()),
			RecordsPerSecond:    recordsPerSec,
			StartTime:           fileStartTime,
			EndTime:             fileEndTime,
			ErrorCount:          0,
			FileReadingTimeMs:   uint64(fileReadingDuration.Milliseconds()), // For tech_log, reading and parsing are concurrent
			RecordParsingTimeMs: uint64(fileReadingDuration.Milliseconds()), // Same as reading time in streaming mode
			DeduplicationTimeMs: 0,                                          // Will be enriched by writer if available
			WritingTimeMs:       0,                                          // Will be enriched by writer if available
		}
		if err := t.metricsCallback(metrics); err != nil {
			log.Warn().Err(err).Str("file", filePath).Msg("Failed to write file parser metrics")
		}
	}

	return nil
}

// openFile opens a log file (supports .zip compression)
func (t *Tailer) openFile(filePath string) error {
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}

	t.currentFile = file

	// Check if file is gzip-compressed
	var reader io.Reader = file
	if strings.HasSuffix(filePath, ".gz") || strings.HasSuffix(filePath, ".zip") {
		gzReader, err := gzip.NewReader(file)
		if err != nil {
			file.Close()
			return fmt.Errorf("failed to create gzip reader: %w", err)
		}
		reader = gzReader
	}

	t.reader = reader
	t.scanner = bufio.NewScanner(reader)

	// Increase buffer size for large lines
	buf := make([]byte, 0, 64*1024)
	t.scanner.Buffer(buf, 1024*1024) // 1MB max line

	log.Info().
		Str("file", filePath).
		Msg("Opened tech log file")

	return nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// saveOffset saves the current offset to storage
func (t *Tailer) saveOffset(ctx context.Context, filePath string, fileSize int64, lastTimestamp time.Time) error {
	if t.offsetStore == nil {
		return nil
	}

	// Get current file position
	currentPos, err := t.currentFile.Seek(0, io.SeekCurrent)
	if err != nil {
		return fmt.Errorf("failed to get current file position: %w", err)
	}

	if t.currentOffset != nil && t.currentOffset.OffsetBytes == currentPos && t.currentOffset.LastLine == t.lineCount {
		return nil
	}

	offset := &offset.TechLogOffset{
		FilePath:      filePath,
		OffsetBytes:   currentPos,
		LastTimestamp: lastTimestamp,
		LastLine:      t.lineCount,
	}

	if err := t.offsetStore.SaveTechLogOffset(ctx, offset); err != nil {
		return fmt.Errorf("failed to save offset: %w", err)
	}

	t.currentOffset = offset

	// Write progress to ClickHouse if callback is provided
	if t.progressCallback != nil {
		// Extract GUIDs from file path (more accurate), fallback to struct fields if extraction failed
		clusterGUID, infobaseGUID, err := ExtractGUIDsFromPath(filePath)
		if err != nil {
			// Use struct fields as fallback
			clusterGUID = t.clusterGUID
			infobaseGUID = t.infobaseGUID
		}
		// Get names by extracted GUIDs (more accurate than struct names)
		progressClusterName, progressInfobaseName := t.getNamesByGUID(clusterGUID, infobaseGUID)
		progress := &domain.FileReadingProgress{
			Timestamp:     time.Now(),
			ParserType:    "tech_log",
			ClusterGUID:   clusterGUID,
			ClusterName:   progressClusterName,
			InfobaseGUID:  infobaseGUID,
			InfobaseName:  progressInfobaseName,
			FilePath:      filePath,
			FileName:      filepath.Base(filePath),
			FileSizeBytes: uint64(fileSize),
			OffsetBytes:   uint64(currentPos),
			RecordsParsed: uint64(t.lineCount),
			LastTimestamp: lastTimestamp,
		}
		if err := t.progressCallback(progress); err != nil {
			log.Warn().Err(err).Str("file", filePath).Msg("Failed to write file reading progress")
		}
	}

	return nil
}

// ++agent TASK-225 [04.11.2026 16:40:00]
// Приём handler и durable checkpoint разделены: повтор flush не вызывает handler второй раз.
type pendingTechLogFile struct {
	info                os.FileInfo
	committed, accepted int64
	lines               int64
	lastSize            int64
	lastMod             time.Time
	retryAt             time.Time
	oversized           *oversizedTechLogFrame
}

const techLogReadBudget = 1024 * 1024

func (t *Tailer) processHistoricalFiles(ctx context.Context, handler func(*domain.TechLogRecord) error) error {
	err := t.processPendingFiles(ctx, handler, true)
	if t.onHistoricalComplete != nil {
		t.onHistoricalComplete(len(t.files))
	}
	return err
}

func (t *Tailer) processNewRecords(ctx context.Context, handler func(*domain.TechLogRecord) error) error {
	return t.processPendingFiles(ctx, handler, false)
}

func (t *Tailer) processPendingFiles(ctx context.Context, handler func(*domain.TechLogRecord) error, initial bool) error {
	t.streamMu.Lock()
	defer t.streamMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.files == nil {
		t.files = make(map[string]*pendingTechLogFile)
	}
	// Обнаружение имён реже чтения append: SSHFS не обязан доставлять filesystem notifications.
	if initial || t.lastFileDiscovery.IsZero() || time.Since(t.lastFileDiscovery) >= 2*time.Second {
		paths, err := t.findAllLogFiles()
		if err != nil {
			return err
		}
		for _, path := range paths {
			if _, exists := t.files[path]; exists {
				continue
			}
			state := &pendingTechLogFile{lastSize: -1}
			if t.offsetStore != nil {
				saved, err := t.offsetStore.GetTechLogOffset(ctx, path)
				if err != nil {
					return err
				}
				if saved != nil {
					state.committed = saved.OffsetBytes
					state.accepted = saved.OffsetBytes
					state.lines = saved.LastLine
				}
			}
			t.files[path] = state
		}
		t.lastFileDiscovery = time.Now()
	}
	paths := make([]string, 0, len(t.files))
	for path := range t.files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil
	}
	limit := 16
	if initial {
		limit = len(paths)
	}
	reads := 0
	start := t.fileCursor % len(paths)
	var firstErr error
	for i := 0; i < len(paths); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		index := (start + i) % len(paths)
		path := paths[index]
		state := t.files[path]
		t.fileCursor = (index + 1) % len(paths)
		if time.Now().Before(state.retryAt) {
			continue
		}
		info, err := os.Stat(path)
		if os.IsNotExist(err) && state.accepted == state.committed {
			delete(t.files, path)
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			state.retryAt = time.Now().Add(5 * time.Second)
			continue
		}
		replaced := state.info != nil && !os.SameFile(state.info, info)
		if replaced || info.Size() < state.accepted {
			// Нельзя уронить уже принятый префикс прежнего поколения при замене файла.
			if err := t.checkpointFile(ctx, path, state); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			state.committed = 0
			state.accepted = 0
			state.lines = 0
			state.lastSize = -1
			state.oversized = nil
		}
		// Uncommitted scan cursor не должен пережить усечение ещё не принятого хвоста.
		if state.oversized != nil && info.Size() < state.oversized.scanOffset {
			state.oversized = nil
			state.lastSize = -1
		}
		state.info = info
		pending := state.accepted > state.committed
		unchanged := state.lastSize == info.Size() && state.lastMod.Equal(info.ModTime())
		if !pending && unchanged {
			continue
		}
		if t.workerLimiter != nil {
			if err := t.workerLimiter.Acquire(ctx); err != nil {
				return err
			}
		}
		err = t.readPendingFile(ctx, path, state, handler)
		if t.workerLimiter != nil {
			t.workerLimiter.Release()
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			state.retryAt = time.Now().Add(5 * time.Second)
		}
		reads++
		if reads >= limit {
			break
		}
	}
	return firstErr
}

// Полный frame может включать LF внутри quoted property. Незавершённый suffix не подтверждается.
// После превышения cap сохраняется только boundary state/cursor, без содержимого frame.
type techLogFrameBoundary struct {
	quote        byte
	quotePending bool
	valueStart   bool
}

type oversizedTechLogFrame struct {
	startOffset, scanOffset int64
	boundary                techLogFrameBoundary
}

func (b *techLogFrameBoundary) append(piece []byte, isJSON bool) bool {
	if !isJSON {
		for _, c := range piece {
			if b.quote != 0 {
				if !b.quotePending {
					if c == b.quote {
						b.quotePending = true
					}
					continue
				}
				if c == b.quote {
					b.quotePending = false // Удвоенная quote может пересечь границу read budget.
					continue
				}
				b.quote = 0
				b.quotePending = false
			}
			if b.valueStart {
				if c == ' ' || c == '\t' {
					continue
				}
				if c == '\'' || c == '"' {
					b.quote = c
				}
				b.valueStart = false
			} else if c == '=' {
				b.valueStart = true
			}
		}
	}
	// JSONL LF — граница записи; validity проверяет parser, а не boundary detector.
	return len(piece) > 0 && piece[len(piece)-1] == '\n' && (isJSON || b.quote == 0)
}

func completeTechLogFrame(frame []byte, isJSON bool) bool {
	var boundary techLogFrameBoundary
	return boundary.append(frame, isJSON)
}

func (t *Tailer) readPendingFile(ctx context.Context, path string, state *pendingTechLogFile, handler func(*domain.TechLogRecord) error) (retErr error) {
	if err := t.checkpointFile(ctx, path, state); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// Сохраняется прежний per-file callback: новая схема чтения не должна отключать его.
	started := time.Now()
	linesAtStart := state.lines
	defer func() {
		parsed := state.lines - linesAtStart
		if t.metricsCallback == nil || parsed == 0 {
			return
		}
		ended := time.Now()
		duration := ended.Sub(started)
		cl, ib, _ := ExtractGUIDsFromPath(path)
		cn, in := t.getNamesByGUID(cl, ib)
		metrics := &domain.ParserMetrics{
			Timestamp: ended, ParserType: "tech_log", ClusterGUID: cl, ClusterName: cn,
			InfobaseGUID: ib, InfobaseName: in, FilePath: path, FileName: filepath.Base(path),
			FilesProcessed: 1, RecordsParsed: uint64(parsed), ParsingTimeMs: uint64(duration.Milliseconds()),
			RecordsPerSecond: float64(parsed) / duration.Seconds(), StartTime: started, EndTime: ended,
			FileReadingTimeMs: uint64(duration.Milliseconds()), RecordParsingTimeMs: uint64(duration.Milliseconds()),
		}
		if err := t.metricsCallback(metrics); err != nil {
			log.Warn().Msg("Failed to write file parser metrics")
		}
	}()
	// В checkpoint попадают только bytes законченных и принятых frames, а не read-ahead файла.
	offsetAtStart := state.accepted
	frameStart := state.accepted
	var boundary techLogFrameBoundary
	if state.oversized != nil {
		offsetAtStart = state.oversized.scanOffset
		frameStart = state.oversized.startOffset
		boundary = state.oversized.boundary
	}
	reader := bufio.NewReader(io.NewSectionReader(file, offsetAtStart, techLogReadBudget+1))
	fileTime, err := ExtractTimestampFromFilename(path)
	if err != nil {
		fileTime = info.ModTime()
	}
	cl, ib, err := ExtractGUIDsFromPath(path)
	if err != nil {
		return err
	}
	defer func() {
		checkpointCtx := ctx
		if ctx.Err() != nil {
			var cancel context.CancelFunc
			checkpointCtx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		if err := t.checkpointFile(checkpointCtx, path, state); err != nil && retErr == nil {
			retErr = err
		}
	}()
	var frame []byte
	var consumed int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		piece, readErr := reader.ReadString('\n')
		consumed += int64(len(piece))
		frameEnd := offsetAtStart + consumed
		complete := boundary.append([]byte(piece), t.isJSON)
		if state.oversized != nil || frameEnd-frameStart > techLogReadBudget {
			// Drain идёт тем же bounded бюджетом, но payload больше не накапливается.
			frame = nil
			state.oversized = &oversizedTechLogFrame{startOffset: frameStart, scanOffset: frameEnd, boundary: boundary}
		} else {
			frame = append(frame, piece...)
		}
		if complete {
			// Только законченный frame можно явно пропустить; partial quoted EOF остаётся pending.
			if state.oversized != nil {
				recordType := "text"
				if t.isJSON {
					recordType = "json"
				}
				log.Error().Str("file", path).Int64("offset_bytes", frameStart).
					Str("record_type", recordType).Str("error_class", "complete_frame_oversized").
					Msg("Skipping complete oversized tech log frame")
			} else if len(bytes.TrimSpace(frame)) > 0 {
				raw := strings.TrimSuffix(strings.TrimSuffix(string(frame), "\n"), "\r")
				var record *domain.TechLogRecord
				recordType := "text"
				if t.isJSON {
					recordType = "json"
					record, err = ParseJSONLine(raw)
				} else {
					record, err = ParseTextLine(raw, fileTime)
				}
				if err != nil {
					// Parser error может содержать payload: выводим только безопасную классификацию.
					log.Error().Str("file", path).Int64("offset_bytes", frameStart).
						Str("record_type", recordType).Str("error_class", "complete_frame_parse_failure").
						Msg("Skipping complete malformed tech log frame")
				} else {
					record.ClusterGUID = cl
					record.InfobaseGUID = ib
					record.ClusterName, record.InfobaseName = t.getNamesByGUID(cl, ib)
					if err = handler(record); err != nil {
						return fmt.Errorf("tech log handler rejected record")
					}
					state.lines++
				}
			}
			// Пустой/невалидный complete frame обработан; valid downstream reject сюда не попадает.
			state.accepted = frameEnd
			state.oversized = nil
			frame = frame[:0]
			frameStart = frameEnd
			boundary = techLogFrameBoundary{}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return readErr
			}
			break
		}
		if consumed >= techLogReadBudget {
			break
		}
	}
	// Partial хвост не считается ошибкой и перечитывается после изменения metadata.
	state.lastSize = info.Size()
	state.lastMod = info.ModTime()
	state.retryAt = time.Time{}
	// При бюджетном выходе прочитан ещё не весь файл: следующий проход продолжает его.
	if offsetAtStart+consumed < info.Size() {
		state.lastSize = -1
	}
	return nil
}

func (t *Tailer) checkpointFile(ctx context.Context, path string, state *pendingTechLogFile) error {
	if state.accepted == state.committed {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.progressCallback != nil {
		cl, ib, _ := ExtractGUIDsFromPath(path)
		cn, in := t.getNamesByGUID(cl, ib)
		size := state.accepted
		if state.info != nil {
			size = state.info.Size()
		}
		p := &domain.FileReadingProgress{Timestamp: time.Now(), ParserType: "tech_log", ClusterGUID: cl, InfobaseGUID: ib, ClusterName: cn, InfobaseName: in, FilePath: path, FileName: filepath.Base(path), FileSizeBytes: uint64(size), OffsetBytes: uint64(state.accepted), RecordsParsed: uint64(state.lines), LastTimestamp: time.Now()}
		if err := t.progressCallback(p); err != nil {
			return err
		}
	}
	if t.offsetStore != nil {
		if err := t.offsetStore.SaveTechLogOffset(ctx, &offset.TechLogOffset{FilePath: path, OffsetBytes: state.accepted, LastTimestamp: time.Now(), LastLine: state.lines}); err != nil {
			return err
		}
	}
	state.committed = state.accepted
	return nil
}

func (t *Tailer) checkpointPendingFiles() {
	t.streamMu.Lock()
	defer t.streamMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for path, state := range t.files {
		if err := t.checkpointFile(ctx, path, state); err != nil {
			log.Error().Err(err).Msg("Tech log checkpoint remains pending")
		}
	}
}

//++agent TASK-225
