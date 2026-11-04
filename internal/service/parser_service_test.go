package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SteelMorgan/1c-log-checker/internal/config"
)

func TestNewParserService(t *testing.T) {
	parserTestDirectory(t)
	// Test with nil config
	_, err := NewParserService(nil)
	if err == nil {
		t.Error("Expected error with nil config")
	}

	// Test with valid config
	cfg := &config.Config{
		ClickHouseHost: "localhost",
		ClickHousePort: 9000,
		ClickHouseDB:   "test",
		ReadOnly:       true, // Don't try to connect
		LogDirs:        []string{},
		TechLogDirs:    []string{},
	}

	service, err := NewParserService(cfg)
	if err != nil {
		t.Fatalf("Failed to create parser service: %v", err)
	}

	if service == nil {
		t.Fatal("Service should not be nil")
	}

	// Test Stop
	if err := service.Stop(); err != nil {
		t.Errorf("Stop failed: %v", err)
	}
}

func TestParserServiceGetClickHouseConn(t *testing.T) {
	parserTestDirectory(t)
	cfg := &config.Config{
		ClickHouseHost: "localhost",
		ClickHousePort: 9000,
		ClickHouseDB:   "test",
		ReadOnly:       true,
		LogDirs:        []string{},
		TechLogDirs:    []string{},
	}

	service, err := NewParserService(cfg)
	if err != nil {
		t.Fatalf("Failed to create parser service: %v", err)
	}

	defer service.Stop()

	// In ReadOnly mode, connection should be nil
	conn := service.GetClickHouseConn()
	if conn != nil {
		t.Error("Expected nil connection in ReadOnly mode")
	}
}

func TestParserServiceContextCancellation(t *testing.T) {
	parserTestDirectory(t)
	cfg := &config.Config{
		ClickHouseHost: "localhost",
		ClickHousePort: 9000,
		ClickHouseDB:   "test",
		ReadOnly:       true,
		LogDirs:        []string{},
		TechLogDirs:    []string{},
	}

	service, err := NewParserService(cfg)
	if err != nil {
		t.Fatalf("Failed to create parser service: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Start service in goroutine
	done := make(chan error, 1)
	go func() {
		done <- service.Start(ctx)
	}()

	// Cancel context after short delay
	time.Sleep(100 * time.Millisecond)
	cancel()

	// Wait for service to stop
	select {
	case err := <-done:
		if err != nil && err != context.Canceled {
			t.Errorf("Unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Service did not stop within timeout")
	}

	// Stop service
	if err := service.Stop(); err != nil {
		t.Errorf("Stop failed: %v", err)
	}
}

func parserTestDirectory(t *testing.T) {
	t.Helper()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "offsets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Error(err)
		}
	})
}

// ++agent TASK-225 [04.11.2026 17:00:00]
func TestTechLogDiscoveryFindsNewInfobasesAndDeduplicatesRoots(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "root-alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	svc := &ParserService{cfg: &config.Config{TechLogDirs: []string{root, filepath.Join(root, "."), alias}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan string, 8)
	stopped := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		svc.discoverTechLogTailers(ctx, 10*time.Millisecond, func(ctx context.Context, path string) { started <- path; <-ctx.Done(); stopped <- path })
		close(done)
	}()
	// До включения ТЖ UUID-каталога нет; появляется именно после запуска discovery.
	time.Sleep(30 * time.Millisecond)
	cluster := "0de031da-e8d9-43de-bb39-7c8bd4d9855c"
	a := filepath.Join(root, cluster, "320f6387-89b5-43fc-b344-67b11f957472")
	b := filepath.Join(root, cluster, "6d2ced7b-03aa-4c8f-a29b-2d004ac4c014")
	for _, path := range []string{a, b} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case path := <-started:
			if seen[path] {
				t.Fatal("duplicate tailer")
			}
			seen[path] = true
		case <-time.After(2 * time.Second):
			t.Fatal("new infobase not discovered")
		}
	}
	time.Sleep(50 * time.Millisecond)
	select {
	case path := <-started:
		t.Fatalf("duplicate root started %s", path)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("discovery did not join workers")
	}
	if len(stopped) != 2 {
		t.Fatalf("stopped workers=%d", len(stopped))
	}
}

//++agent TASK-225

// ++agent TASK-225 [04.11.2026 16:40:00]
func TestTechLogDiscoveryHonorsMappedSourceUUIDs(t *testing.T) {
	root := t.TempDir()
	cl := "0de031da-e8d9-43de-bb39-7c8bd4d9855c"
	ib := "320f6387-89b5-43fc-b344-67b11f957472"
	foreign := "8ad962d4-4757-4399-b11b-825ca6392187"
	unknown := "6d2ced7b-03aa-4c8f-a29b-2d004ac4c014"
	for _, path := range []string{filepath.Join(root, cl, ib), filepath.Join(root, foreign, ib), filepath.Join(root, cl, unknown)} {
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	mapPath := filepath.Join(t.TempDir(), "map.yaml")
	manifest := filepath.Join(t.TempDir(), "sources.conf")
	yaml := fmt.Sprintf("targets:\n  dev:\n    parser_techlog_root: %s\n    clusters: [%s]\nclusters:\n  %s: {name: test}\ninfobases:\n  %s: {name: test, cluster_guid: %s}\n", root, cl, cl, ib, cl)
	if err := os.WriteFile(mapPath, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("dev|x|x|x|x|x|x|x|"+root+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := &ParserService{cfg: &config.Config{TechLogDirs: []string{root}, ClusterMapPath: mapPath, SourcesFile: manifest}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		svc.discoverTechLogTailers(ctx, 10*time.Millisecond, func(ctx context.Context, path string) { started <- path; <-ctx.Done() })
		close(done)
	}()
	select {
	case path := <-started:
		if path != filepath.Join(root, cl, ib) {
			t.Fatalf("foreign source started: %s", path)
		}
	case <-time.After(time.Second):
		t.Fatal("approved source not started")
	}
	time.Sleep(40 * time.Millisecond)
	select {
	case path := <-started:
		t.Fatalf("foreign/unknown source started: %s", path)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("discovery stop timeout")
	}
}

//++agent TASK-225
