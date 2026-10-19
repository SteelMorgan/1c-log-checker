package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// RestoreTechLogHandler handles restore_techlog MCP tool
type RestoreTechLogHandler struct {
	configDir string // Directory for logcfg.xml files
}

// NewRestoreTechLogHandler creates a new handler
func NewRestoreTechLogHandler(configDir string) *RestoreTechLogHandler {
	return &RestoreTechLogHandler{
		configDir: configDir,
	}
}

// RestoreTechLog restores logcfg.xml from logcfg.xml.OLD
func (h *RestoreTechLogHandler) RestoreTechLog(ctx context.Context, configPath string) error {
	// Use default path if not provided
	if configPath == "" {
		configPath = filepath.Join(h.configDir, "logcfg.xml")
	}

	present, absent, err := techLogBackupState(configPath)
	if err != nil {
		return err
	}
	if absent {
		marker, err := os.ReadFile(configPath + ".OLD.absent")
		if err != nil {
			return err
		}
		if string(marker) != absentTechLogMarker {
			return fmt.Errorf("INVALID_ABSENCE_BACKUP")
		}
		if err = os.Remove(configPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return os.Remove(configPath + ".OLD.absent")
	}
	if !present {
		return fmt.Errorf("BACKUP_NOT_FOUND")
	}
	// POSIX rename заменяет current без предварительного удаления; при ошибке backup остаётся.
	return os.Rename(configPath+".OLD", configPath)
}
