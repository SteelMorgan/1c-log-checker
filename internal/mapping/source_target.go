package mapping

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SourceTarget связывает существующий source ID с локальными mount, а не выдаёт права.
type SourceTarget struct {
	ConfigDir         string              `yaml:"config_dir"`
	NativeTechlogRoot string              `yaml:"native_techlog_root"`
	ParserTechlogRoot string              `yaml:"parser_techlog_root"`
	EventRoot         string              `yaml:"event_root"`
	ConfigWritable    bool                `yaml:"config_writable"`
	Clusters          []string            `yaml:"clusters"`
	LegacyAliases     map[string][]string `yaml:"legacy_aliases"` // exact IB -> подтверждённые aliases
}

type SourceRegistry struct {
	Map          *ClusterMap
	IDs          map[string]bool
	DefaultDir   string
	DefaultRoots []string
}

func NewSourceRegistry(cm *ClusterMap, manifest, defaultDir string, roots []string) (*SourceRegistry, error) {
	r := &SourceRegistry{Map: cm, IDs: map[string]bool{}, DefaultDir: defaultDir, DefaultRoots: roots}
	if len(cm.Targets) == 0 {
		return r, nil
	}
	f, e := os.Open(manifest)
	if e != nil {
		return nil, fmt.Errorf("SOURCE_MANIFEST_UNAVAILABLE: %w", e)
	}
	defer f.Close()
	sourceRoots := map[string]string{}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "|")
		if len(fields) != 9 || fields[0] == "" || r.IDs[fields[0]] {
			return nil, fmt.Errorf("INVALID_SOURCE_MANIFEST")
		}
		if !filepath.IsAbs(fields[8]) {
			return nil, fmt.Errorf("INVALID_SOURCE_ROOT")
		}
		sourceRoots[fields[0]] = fields[8]
		r.IDs[fields[0]] = true
	}
	if e = scan.Err(); e != nil {
		return nil, e
	}
	for id, t := range cm.Targets {
		for _, root := range []string{t.EventRoot, t.NativeTechlogRoot, t.ParserTechlogRoot} {
			if root != "" && !filepath.IsAbs(root) {
				return nil, fmt.Errorf("INVALID_TARGET_ROOT")
			}
		}
		if t.EventRoot != "" && !within(sourceRoots[id], t.EventRoot) {
			return nil, fmt.Errorf("FOREIGN_EVENT_SOURCE_ROOT")
		}
		if t.ParserTechlogRoot != "" && !within(sourceRoots[id], t.ParserTechlogRoot) {
			return nil, fmt.Errorf("FOREIGN_TECHLOG_SOURCE_ROOT")
		}
		for ib := range t.LegacyAliases {
			if !contains(t.Clusters, cm.GetClusterGUIDForInfobase(ib)) {
				return nil, fmt.Errorf("INVALID_ALIAS_IB_BINDING")
			}
		}
		for _, cl := range t.Clusters {
			if _, ok := cm.Clusters[cl]; !ok {
				return nil, fmt.Errorf("UNKNOWN_TARGET_CLUSTER")
			}
		}
		if !r.IDs[id] {
			return nil, fmt.Errorf("TARGET_SOURCE_UNCONFIGURED: %s", id)
		}
		if t.ConfigDir != "" && !filepath.IsAbs(t.ConfigDir) {
			return nil, fmt.Errorf("INVALID_TARGET_CONFIG_DIR")
		}
	}
	return r, nil
}
func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
func within(root, path string) bool {
	if root == "" {
		return false
	}
	rel, e := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func (r *SourceRegistry) Resolve(id, cluster, ib, path string, write bool) (string, SourceTarget, string, error) {
	if ib != "" {
		expected := r.Map.GetClusterGUIDForInfobase(ib)
		if expected == "" || cluster != "" && cluster != expected {
			return "", SourceTarget{}, "", fmt.Errorf("SOURCE_CLUSTER_IB_MISMATCH")
		}
		cluster = expected
	}
	// Старый single-DEV контракт сохраняется только без чужого mapped cluster.
	if len(r.Map.Targets) == 0 {
		if id != "" && id != "dev" {
			return "", SourceTarget{}, "", fmt.Errorf("TARGET_UNCONFIGURED")
		}
		if cluster != "" {
			return "", SourceTarget{}, "", fmt.Errorf("TARGET_CLUSTER_BINDING_REQUIRED")
		}
		t := SourceTarget{ConfigDir: r.DefaultDir, ConfigWritable: true}
		return resolvedConfigPath("dev", t, path)
	}
	if id == "" {
		if cluster == "" {
			id = "dev"
		} else {
			for key, t := range r.Map.Targets {
				if contains(t.Clusters, cluster) {
					if id != "" {
						return "", t, "", fmt.Errorf("AMBIGUOUS_TARGET")
					}
					id = key
				}
			}
		}
	}
	t, ok := r.Map.Targets[id]
	if !ok || !r.IDs[id] {
		return "", t, "", fmt.Errorf("TARGET_UNCONFIGURED")
	}
	if cluster != "" && !contains(t.Clusters, cluster) {
		return "", t, "", fmt.Errorf("SOURCE_CLUSTER_MISMATCH")
	}
	if write && !t.ConfigWritable {
		return "", t, "", fmt.Errorf("CAPABILITY_READ_ONLY")
	}
	return resolvedConfigPath(id, t, path)
}

// Единая проверка canonical path для target и прежнего DEV default.
func resolvedConfigPath(id string, t SourceTarget, path string) (string, SourceTarget, string, error) {
	if path == "" {
		path = filepath.Join(t.ConfigDir, "logcfg.xml")
	}
	if !filepath.IsAbs(path) || !within(t.ConfigDir, path) {
		return "", t, "", fmt.Errorf("FOREIGN_CONFIG_PATH")
	}
	real, e := filepath.EvalSymlinks(filepath.Dir(path))
	if e != nil {
		return "", t, "", fmt.Errorf("TARGET_CONFIG_UNAVAILABLE: %w", e)
	}
	root, e := filepath.EvalSymlinks(t.ConfigDir)
	if e != nil || !within(root, real) {
		return "", t, "", fmt.Errorf("FOREIGN_CONFIG_PATH")
	}
	for _, file := range []string{path, path + ".OLD", path + ".OLD.absent"} {
		st, e := os.Lstat(file)
		if e == nil && st.Mode()&os.ModeSymlink != 0 {
			return "", t, "", fmt.Errorf("CONFIG_SYMLINK_NOT_ALLOWED")
		}
	}
	return id, t, path, nil
}

// CanonicalCluster требует точный source root + IB; Clst конфликт не скрывается.
func (cm *ClusterMap) CanonicalCluster(path, ib, observed string) (string, error) {
	expected := cm.GetClusterGUIDForInfobase(ib)
	if expected == "" {
		return observed, nil
	}
	matches := 0
	for _, t := range cm.Targets {
		if within(t.EventRoot, path) && !contains(t.Clusters, expected) {
			return "", fmt.Errorf("SOURCE_IB_MAPPING_CONFLICT")
		}
		if within(t.EventRoot, path) && contains(t.Clusters, expected) {
			matches++
		}
	}
	if matches == 0 {
		return observed, nil
	}
	if matches != 1 {
		return "", fmt.Errorf("AMBIGUOUS_INGEST_SOURCE")
	}
	if observed != expected && !strings.HasPrefix(observed, "reg_") && observed != "unknown" {
		return "", fmt.Errorf("CLUSTER_MAPPING_CONFLICT")
	}
	return expected, nil
}
func (cm *ClusterMap) EventClusterIDs(cluster, ib string) []string {
	ids := []string{cluster}
	if cm.GetClusterGUIDForInfobase(ib) != cluster {
		return ids
	}
	matches := 0
	var aliases []string
	for _, t := range cm.Targets {
		if contains(t.Clusters, cluster) && t.EventRoot != "" {
			matches++
			aliases = t.LegacyAliases[ib]
		}
	}
	if matches == 1 {
		for _, a := range aliases {
			if strings.HasPrefix(a, "reg_") && !contains(ids, a) {
				ids = append(ids, a)
			}
		}
	}
	return ids
}

// ValidateSelection не выбирает иной источник при неизвестном ID.
func (cm *ClusterMap) ValidateSelection(id, cluster, ib string) error {
	if id == "" {
		return nil
	}
	t, ok := cm.Targets[id]
	if !ok {
		return fmt.Errorf("TARGET_UNCONFIGURED")
	}
	if !contains(t.Clusters, cluster) || cm.GetClusterGUIDForInfobase(ib) != cluster {
		return fmt.Errorf("SOURCE_CLUSTER_IB_MISMATCH")
	}
	return nil
}
