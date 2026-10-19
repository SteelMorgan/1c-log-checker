package handlers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

// SaveTechLogHandler handles save_techlog MCP tool
type SaveTechLogHandler struct {
	configDir string // Directory for logcfg.xml files
}

// NewSaveTechLogHandler creates a new handler
func NewSaveTechLogHandler(configDir string) *SaveTechLogHandler {
	return &SaveTechLogHandler{
		configDir: configDir,
	}
}

// SaveTechLog saves current logcfg.xml as logcfg.xml.OLD
func (h *SaveTechLogHandler) SaveTechLog(ctx context.Context, configPath string) error {
	// Use default path if not provided
	if configPath == "" {
		configPath = filepath.Join(h.configDir, "logcfg.xml")
	}

	present, absent, err := techLogBackupState(configPath)
	if err != nil {
		return err
	}
	if present || absent {
		return fmt.Errorf("BACKUP_ALREADY_EXISTS")
	}
	data, err := os.ReadFile(configPath)
	if os.IsNotExist(err) {
		return writeExclusiveTechLogBackup(configPath+".OLD.absent", []byte(absentTechLogMarker), 0600)
	}
	if err != nil {
		return fmt.Errorf("failed to read config file: %w", err)
	}
	st, err := os.Stat(configPath)
	if err != nil {
		return err
	}
	return writeExclusiveTechLogBackup(configPath+".OLD", data, st.Mode().Perm())
}
