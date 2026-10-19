package mcp

import (
	"context"
	"errors"
	"fmt"
	"github.com/SteelMorgan/1c-log-checker/internal/handlers"
	"os"
	"path/filepath"
	"strings"
)

type absentTechLogConfig struct {
	Status     string `json:"status"`
	Exists     bool   `json:"exists"`
	SourceID   string `json:"source_id"`
	ConfigPath string `json:"config_path"`
}

func (s *Server) techConfigOperation(ctx context.Context, op string, args map[string]interface{}, params handlers.ConfigureTechLogParams) (interface{}, error) {
	value := func(k string) (string, error) {
		v, ok := args[k]
		if !ok {
			return "", nil
		}
		x, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("INVALID_TARGET_ARGUMENT: %s", k)
		}
		return x, nil
	}
	id, e := value("source_id")
	if e != nil {
		return nil, e
	}
	cl, e := value("cluster_guid")
	if e != nil {
		return nil, e
	}
	ib, e := value("infobase_guid")
	if e != nil {
		return nil, e
	}
	path, e := value("config_path")
	if e != nil {
		return nil, e
	}
	id, t, path, e := s.sources.Resolve(id, cl, ib, path, op != "get")
	if e != nil {
		return nil, e
	}
	switch op {
	case "get":
		data, err := s.getTechCfgHandler.GetTechLogConfig(ctx, path)
		if errors.Is(err, os.ErrNotExist) {
			return absentTechLogConfig{Status: "absent", Exists: false, SourceID: id, ConfigPath: path}, nil
		}
		return data, err
	case "save":
		e = s.saveTechHandler.SaveTechLog(ctx, path)
	case "restore":
		e = s.restoreTechHandler.RestoreTechLog(ctx, path)
	case "disable":
		e = s.disableTechHandler.DisableTechLog(ctx, path)
	case "configure":
		params.ConfigPath = path
		// Native output path принадлежит выбранному source, parser mount не подставляется в 1С.
		if t.NativeTechlogRoot != "" {
			if !pathWithin(t.NativeTechlogRoot, params.Location) {
				return nil, fmt.Errorf("FOREIGN_TECHLOG_LOCATION")
			}
		}
		roots := s.cfg.TechLogDirs
		if t.NativeTechlogRoot != "" {
			roots = []string{t.NativeTechlogRoot}
		}
		return handlers.NewConfigureTechLogHandler(t.ConfigDir, roots).ConfigureTechLog(ctx, params)
	default:
		return nil, fmt.Errorf("UNKNOWN_TECHLOG_OPERATION")
	}
	if e != nil {
		return nil, e
	}
	return map[string]interface{}{"status": op + "d", "source_id": id, "config_path": path}, nil
}

func pathWithin(root, path string) bool {
	rel, e := filepath.Rel(root, path)
	return e == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
