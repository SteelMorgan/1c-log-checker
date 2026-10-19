package eventlog

import (
	"context"
	"fmt"
	"github.com/SteelMorgan/1c-log-checker/internal/logreader"
	"github.com/SteelMorgan/1c-log-checker/internal/offset"
	"os"
	"path/filepath"
	"strings"
)

// InitializeTailLocation не считает LGF-only/пустой mount завершённым snapshot.
// Маркер принадлежит IB/path, не cluster label: смена reg_* на canonical GUID
// не сбрасывает прогресс. Existing store атомарно сохраняет только missing offsets.
func InitializeTailLocation(ctx context.Context, store *offset.BoltDBStore, loc logreader.LogLocation) (bool, error) {
	key := "ib-v2:" + filepath.Clean(loc.BasePath)
	done, err := store.EventLogTailInitialized(key)
	if err != nil || done {
		return done, err
	}
	sizes := map[string]int64{}
	nonempty := false
	for _, path := range loc.LgpFiles {
		st, err := os.Stat(path)
		if err != nil {
			return false, fmt.Errorf("tail stat: %w", err)
		}
		if !st.Mode().IsRegular() {
			return false, fmt.Errorf("tail source is not a regular file")
		}
		sizes[path] = st.Size()
		nonempty = nonempty || st.Size() > 0
	}
	if !nonempty {
		return false, nil
	}
	if loc.ClusterGUID == "" || loc.ClusterGUID == "00000000-0000-0000-0000-000000000000" || strings.HasPrefix(loc.ClusterGUID, "reg_") || loc.ClusterGUID == "unknown" {
		return false, fmt.Errorf("tail source has unresolved cluster GUID")
	}
	if err = store.InitializeEventLogTail(ctx, key, sizes); err != nil {
		return false, err
	}
	return true, nil
}

// Snapshot выполняется до workers; root v1 не доказывает инициализацию поздней IB.
func InitializeTailRoots(ctx context.Context, store *offset.BoltDBStore, roots []string, locations []logreader.LogLocation) error {
	for _, root := range roots {
		found := false
		for _, loc := range locations {
			if !strings.HasPrefix(loc.BasePath, root+string(filepath.Separator)) {
				continue
			}
			found = true
			if _, err := InitializeTailLocation(ctx, store, loc); err != nil {
				return err
			}
		}
		if !found {
			return fmt.Errorf("tail root has no discovered infobase: %s", root)
		}
	}
	return nil
}
