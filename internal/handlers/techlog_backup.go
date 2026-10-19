package handlers

import (
	"fmt"
	"os"
)

const absentTechLogMarker = "logchecker-logcfg-absent-v1\n"

// Единственный backup принадлежит текущему maintenance window; чужой не затираем.
func techLogBackupState(path string) (bool, bool, error) {
	exists := func(p string) (bool, error) {
		st, e := os.Lstat(p)
		if os.IsNotExist(e) {
			return false, nil
		}
		if e != nil {
			return false, e
		}
		if !st.Mode().IsRegular() {
			return false, fmt.Errorf("INVALID_BACKUP_FILE")
		}
		return true, nil
	}
	present, e := exists(path + ".OLD")
	if e != nil {
		return false, false, e
	}
	absent, e := exists(path + ".OLD.absent")
	if e != nil {
		return false, false, e
	}
	if present && absent {
		return false, false, fmt.Errorf("BACKUP_STATE_CONFLICT")
	}
	return present, absent, nil
}
func writeExclusiveTechLogBackup(path string, data []byte, mode os.FileMode) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if e != nil {
		return e
	}
	complete := false
	defer func() {
		f.Close()
		if !complete {
			os.Remove(path)
		}
	}()
	if _, e = f.Write(data); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = f.Chmod(mode); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	complete = true
	return nil
}
