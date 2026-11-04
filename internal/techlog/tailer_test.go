package techlog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SteelMorgan/1c-log-checker/internal/domain"
	"github.com/SteelMorgan/1c-log-checker/internal/offset"
)

func TestTailerProcessNewRecordsDoesNotWriteProgressWhileIdle(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	clusterGUID := "0de031da-e8d9-43de-bb39-7c8bd4d9855c"
	infobaseGUID := "320f6387-89b5-43fc-b344-67b11f957472"
	logDir := filepath.Join(tmpDir, clusterGUID, infobaseGUID, "rphost_1")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatalf("failed to create log dir: %v", err)
	}

	logPath := filepath.Join(logDir, "26062410.log")
	line := "00:00.000001-1,SCALL,0,level=INFO,process=1cv8,OSThread=1,ClientID=1\n"
	if err := os.WriteFile(logPath, []byte(line), 0o644); err != nil {
		t.Fatalf("failed to write tech log file: %v", err)
	}

	store, err := offset.NewBoltDBStore(filepath.Join(tmpDir, "offsets.db"))
	if err != nil {
		t.Fatalf("failed to create offset store: %v", err)
	}
	defer store.Close()

	progressCalls := 0
	tailer := NewTailer(
		tmpDir,
		false,
		store,
		1,
		func(progress *domain.FileReadingProgress) error {
			progressCalls++
			return nil
		},
		nil,
		clusterGUID,
		infobaseGUID,
		"cluster",
		"infobase",
		nil,
		nil,
	)

	var handledRecords int
	handler := func(record *domain.TechLogRecord) error {
		handledRecords++
		return nil
	}

	if err := tailer.processNewRecords(ctx, handler); err != nil {
		t.Fatalf("first processNewRecords failed: %v", err)
	}
	if handledRecords != 1 {
		t.Fatalf("expected 1 handled record after first pass, got %d", handledRecords)
	}
	if progressCalls != 1 {
		t.Fatalf("expected one progress write after first pass, got %d", progressCalls)
	}

	if err := tailer.processNewRecords(ctx, handler); err != nil {
		t.Fatalf("idle processNewRecords failed: %v", err)
	}
	if handledRecords != 1 {
		t.Fatalf("idle pass should not parse more records, got %d handled records", handledRecords)
	}
	if progressCalls != 1 {
		t.Fatalf("idle pass should not write progress again, got %d calls", progressCalls)
	}

	stored, err := store.GetTechLogOffset(ctx, logPath)
	if err != nil {
		t.Fatalf("failed to read stored offset: %v", err)
	}
	if stored == nil {
		t.Fatal("expected stored techlog offset")
	}
	if stored.OffsetBytes == 0 || stored.LastLine != 1 {
		t.Fatalf("unexpected stored offset: offset=%d line=%d", stored.OffsetBytes, stored.LastLine)
	}
	if time.Since(stored.LastTimestamp) > 24*time.Hour {
		t.Fatalf("unexpected stale timestamp: %s", stored.LastTimestamp)
	}
}

// ++agent TASK-225 [04.11.2026 17:00:00]
// Проверки используют реальные временные файлы и BoltDB, без внешней базы и PROD.
const testTechLine = "00:00.000001-1,SCALL,0,level=INFO,process=1cv8,ClientID=1\n"

func newStreamingTailer(t *testing.T, progress FileProgressCallback) (*Tailer, *offset.BoltDBStore, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "0de031da-e8d9-43de-bb39-7c8bd4d9855c", "320f6387-89b5-43fc-b344-67b11f957472")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	store, err := offset.NewBoltDBStore(filepath.Join(root, "offsets.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	tailer := NewTailer(dir, false, store, 1, progress, nil, "", "", "", "", nil, nil)
	return tailer, store, dir
}
func writeTechFile(t *testing.T, path, content string, appendFile bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if appendFile {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(content)
	closeErr := f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
}
func assertTechOffset(t *testing.T, store *offset.BoltDBStore, path string, want int64) {
	t.Helper()
	saved, err := store.GetTechLogOffset(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	got := int64(0)
	if saved != nil {
		got = saved.OffsetBytes
	}
	if got != want {
		t.Fatalf("offset=%d want=%d", got, want)
	}
}
func TestTailerReadsAllPIDFilesAndAppendsOlderFile(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	a := filepath.Join(dir, "rphost_1", "26062409.log")
	b := filepath.Join(dir, "rphost_2", "26062410.log")
	writeTechFile(t, a, testTechLine, false)
	writeTechFile(t, b, testTechLine, false)
	count := 0
	handler := func(*domain.TechLogRecord) error { count++; return nil }
	run := func() {
		t.Helper()
		if err := tailer.processNewRecords(context.Background(), handler); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if count != 2 {
		t.Fatalf("initial records=%d", count)
	}
	writeTechFile(t, a, testTechLine, true)
	writeTechFile(t, b, testTechLine, true)
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(a, old, old); err != nil {
		t.Fatal(err)
	}
	run()
	run()
	if count != 4 {
		t.Fatalf("append/idle records=%d", count)
	}
	c := filepath.Join(dir, "rphost_3", "26062408.log")
	writeTechFile(t, c, testTechLine, false)
	tailer.lastFileDiscovery = time.Time{}
	run()
	run()
	if count != 5 {
		t.Fatalf("new older file/rediscovery records=%d", count)
	}
	assertTechOffset(t, store, a, int64(2*len(testTechLine)))
	assertTechOffset(t, store, b, int64(2*len(testTechLine)))
	assertTechOffset(t, store, c, int64(len(testTechLine)))
}
func TestTailerPartialMultilineAndRestartResume(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	partial := "00:00.000002-1,EXCP,0,Descr='first line\n"
	writeTechFile(t, path, testTechLine+partial, false)
	count := 0
	handler := func(*domain.TechLogRecord) error { count++; return nil }
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("partial delivered: %d", count)
	}
	assertTechOffset(t, store, path, int64(len(testTechLine)))
	// Новый экземпляр читает именно committed prefix, не позицию buffered reader.
	resumed := NewTailer(dir, false, store, 1, nil, nil, "", "", "", "", nil, nil)
	suffix := "second ''quoted'' line',SessionID=1"
	writeTechFile(t, path, suffix, true)
	if err := resumed.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("frame without final LF delivered")
	}
	writeTechFile(t, path, "\n", true)
	if err := resumed.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("completed multiline records=%d", count)
	}
	assertTechOffset(t, store, path, int64(len(testTechLine+partial+suffix+"\n")))
	if err := resumed.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal("idle duplicate")
	}
}
func TestTailerRejectedRecordDoesNotAdvanceOffset(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	writeTechFile(t, path, testTechLine+testTechLine, false)
	calls := 0
	reject := true
	handler := func(*domain.TechLogRecord) error {
		calls++
		if reject && calls == 2 {
			return fmt.Errorf("reject")
		}
		return nil
	}
	if err := tailer.processNewRecords(context.Background(), handler); err == nil {
		t.Fatal("expected rejection")
	}
	assertTechOffset(t, store, path, int64(len(testTechLine)))
	reject = false
	tailer.files[path].retryAt = time.Time{}
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("accepted prefix replayed: calls=%d", calls)
	}
	assertTechOffset(t, store, path, int64(2*len(testTechLine)))
}
func TestTailerFlushFailureRetainsPendingPrefixWithoutRedelivery(t *testing.T) {
	fail := true
	flushes := 0
	tailer, store, dir := newStreamingTailer(t, func(*domain.FileReadingProgress) error {
		flushes++
		if fail {
			return fmt.Errorf("flush failed")
		}
		return nil
	})
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	writeTechFile(t, path, testTechLine, false)
	calls := 0
	handler := func(*domain.TechLogRecord) error { calls++; return nil }
	if err := tailer.processNewRecords(context.Background(), handler); err == nil {
		t.Fatal("expected flush error")
	}
	assertTechOffset(t, store, path, 0)
	fail = false
	tailer.files[path].retryAt = time.Time{}
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || flushes != 2 {
		t.Fatalf("calls=%d flushes=%d", calls, flushes)
	}
	assertTechOffset(t, store, path, int64(len(testTechLine)))
}
func TestTailerCancelWaitsForCheckpointAndClosesFiles(t *testing.T) {
	fail := true
	tailer, store, dir := newStreamingTailer(t, func(*domain.FileReadingProgress) error {
		if fail {
			return fmt.Errorf("retry")
		}
		return nil
	})
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	writeTechFile(t, path, testTechLine, false)
	calls := 0
	if err := tailer.processNewRecords(context.Background(), func(*domain.TechLogRecord) error { calls++; return nil }); err == nil {
		t.Fatal("expected pending checkpoint")
	}
	fail = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tailer.Start(ctx, func(*domain.TechLogRecord) error { calls++; return nil }); err != context.Canceled {
		t.Fatalf("stop error=%v", err)
	}
	assertTechOffset(t, store, path, int64(len(testTechLine)))
	if calls != 1 {
		t.Fatalf("calls=%d", calls)
	}
	resumed := NewTailer(dir, false, store, 1, nil, nil, "", "", "", "", nil, nil)
	if err := resumed.processNewRecords(context.Background(), func(*domain.TechLogRecord) error { calls++; return nil }); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("clean resume replayed committed record")
	}
}

//++agent TASK-225

// ++agent TASK-225 [04.11.2026 16:40:00]
func TestTailerLiveDiscoveryAndAppendWithoutManualRescan(t *testing.T) {
	tailer, _, dir := newStreamingTailer(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	accepted := make(chan struct{}, 16)
	done := make(chan error, 1)
	go func() {
		done <- tailer.Start(ctx, func(*domain.TechLogRecord) error { accepted <- struct{}{}; return nil })
	}()
	await := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			select {
			case <-accepted:
			case <-time.After(4 * time.Second):
				t.Fatal("live file/append not discovered")
			}
		}
	}
	// Имена обоих PID-файлов появляются после initial scan; mtime не задаёт watermark.
	time.Sleep(100 * time.Millisecond)
	a := filepath.Join(dir, "rphost_1", "26062409.log")
	b := filepath.Join(dir, "rphost_2", "26062410.log")
	writeTechFile(t, a, testTechLine, false)
	writeTechFile(t, b, testTechLine, false)
	await(2)
	writeTechFile(t, a, testTechLine, true)
	writeTechFile(t, b, testTechLine, true)
	await(2)
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("stop=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("tailer did not stop")
	}
	select {
	case <-accepted:
		t.Fatal("duplicate accepted record")
	default:
	}
}

//++agent TASK-225

// ++agent TASK-225 [04.11.2026 16:40:00]
func TestTailerRetainsExistingPerFileMetricsCallback(t *testing.T) {
	tailer, _, dir := newStreamingTailer(t, nil)
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	writeTechFile(t, path, testTechLine, false)
	callbacks := 0
	tailer.metricsCallback = func(m *domain.ParserMetrics) error {
		callbacks++
		if m.FilePath != path || m.ParserType != "tech_log" || m.FilesProcessed != 1 || m.RecordsParsed != 1 {
			t.Fatalf("unexpected existing metric fields: %+v", m)
		}
		return nil
	}
	for i := 0; i < 2; i++ {
		if err := tailer.processNewRecords(context.Background(), func(*domain.TechLogRecord) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if callbacks != 1 {
		t.Fatalf("metrics callbacks=%d", callbacks)
	}
}

//++agent TASK-225

// ++agent TASK-225 [04.11.2026 17:10:00]
func TestTailerCompleteBlankAndMalformedFramesDoNotBlockFollowingRecord(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	content := testTechLine + "\n\r\n \t\r\n" + "not-a-techlog-record\n" + testTechLine
	writeTechFile(t, path, content, false)
	calls := 0
	handler := func(*domain.TechLogRecord) error { calls++; return nil }
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("valid records=%d want2", calls)
	}
	assertTechOffset(t, store, path, int64(len(content)))
	resumed := NewTailer(dir, false, store, 1, nil, nil, "", "", "", "", nil, nil)
	if err := resumed.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("clean resume replayed consumed complete frames")
	}
}
func TestTailerJSONLinesMalformedThenValidAndPendingEOF(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	tailer.isJSON = true
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	valid := `{"ts":"2025-01-15T10:30:45.123456","duration":"1","name":"SCALL"}`
	completed := " \t\n" + "{broken json}\n" + valid + "\n"
	pending := `{"name":"EXCP"}`
	writeTechFile(t, path, completed+pending, false)
	calls := 0
	handler := func(*domain.TechLogRecord) error { calls++; return nil }
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("valid records=%d want1", calls)
	}
	assertTechOffset(t, store, path, int64(len(completed)))
	writeTechFile(t, path, "\n", true)
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("appended LF records=%d want2", calls)
	}
	assertTechOffset(t, store, path, int64(len(completed+pending+"\n")))
}

//++agent TASK-225

// ++agent TASK-225 [04.11.2026 17:20:00]
func TestTailerClosedOversizedFrameContinuesToFollowingValidRecord(t *testing.T) {
	header := "00:00.000001-1,EXCP,0,Descr='"
	cases := map[string]string{
		"two_physical_lines": header + strings.Repeat("a", 600*1024) + "\n" + strings.Repeat("b", 600*1024) + "'\n",
		// Удвоенная quote пересекает budget; похожая на запись строка внутри property не boundary.
		"escaped_quote_at_budget": header + strings.Repeat("a", techLogReadBudget-len(header)) + "''\n" + testTechLine + "still quoted'\n",
	}
	for name, oversized := range cases {
		t.Run(name, func(t *testing.T) {
			tailer, store, dir := newStreamingTailer(t, nil)
			path := filepath.Join(dir, "rphost_1", "26062410.log")
			content := oversized + testTechLine
			writeTechFile(t, path, content, false)
			calls := 0
			handler := func(*domain.TechLogRecord) error { calls++; return nil }
			if err := tailer.processNewRecords(context.Background(), handler); err != nil {
				t.Fatal(err)
			}
			if calls != 0 || tailer.files[path].oversized == nil {
				t.Fatal("oversized prefix was delivered or continuation lost")
			}
			assertTechOffset(t, store, path, 0)
			for i := 0; i < 4 && calls == 0; i++ {
				if err := tailer.processNewRecords(context.Background(), handler); err != nil {
					t.Fatal(err)
				}
			}
			if calls != 1 {
				t.Fatalf("following valid records=%d want1", calls)
			}
			assertTechOffset(t, store, path, int64(len(content)))
			if tailer.files[path].oversized != nil {
				t.Fatal("completed discard retained")
			}
			if err := tailer.processNewRecords(context.Background(), handler); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatal("idle duplicated following valid record")
			}
		})
	}
}
func TestTailerOversizedPartialAwaitsAppendAndRejectedNextRecordDoesNotAdvance(t *testing.T) {
	tailer, store, dir := newStreamingTailer(t, nil)
	path := filepath.Join(dir, "rphost_1", "26062410.log")
	partial := "00:00.000001-1,EXCP,0,Descr='" + strings.Repeat("a", 600*1024) + "\n" + strings.Repeat("b", 600*1024)
	writeTechFile(t, path, partial, false)
	attempts, accepted := 0, 0
	reject := true
	handler := func(*domain.TechLogRecord) error {
		attempts++
		if reject {
			return fmt.Errorf("reject")
		}
		accepted++
		return nil
	}
	for i := 0; i < 3; i++ {
		if err := tailer.processNewRecords(context.Background(), handler); err != nil {
			t.Fatal(err)
		}
	}
	state := tailer.files[path]
	if attempts != 0 || state.oversized == nil || state.oversized.scanOffset != int64(len(partial)) {
		t.Fatal("incomplete oversized frame must await append")
	}
	assertTechOffset(t, store, path, 0)
	closeFrame := "'\n"
	writeTechFile(t, path, closeFrame+testTechLine, true)
	if err := tailer.processNewRecords(context.Background(), handler); err == nil {
		t.Fatal("expected following valid handler rejection")
	}
	assertTechOffset(t, store, path, int64(len(partial+closeFrame)))
	if attempts != 1 || accepted != 0 || state.oversized != nil {
		t.Fatal("invalid discard/reject state")
	}
	reject = false
	state.retryAt = time.Time{}
	if err := tailer.processNewRecords(context.Background(), handler); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 || accepted != 1 {
		t.Fatalf("attempts=%d accepted=%d", attempts, accepted)
	}
	assertTechOffset(t, store, path, int64(len(partial+closeFrame+testTechLine)))
}

//++agent TASK-225
