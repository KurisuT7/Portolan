package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"
)

// panelBackup creates a consistent single-file SQLite snapshot and streams it
// to the administrator as an attachment. Concurrent exports are rejected with
// 409 Conflict so snapshot creation does not pile up on disk.
func (s *Server) panelBackup(w http.ResponseWriter, r *http.Request) {
	if !s.backupMu.TryLock() {
		writeError(w, http.StatusConflict, "已有数据库备份正在导出，请稍后再试")
		return
	}
	defer s.backupMu.Unlock()

	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(archiveWriteTimeout))

	snapshotPath, cleanup, err := s.store.Snapshot(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			s.logger.Warn("panel backup canceled", "client", s.clientIP(r), "error", err)
			return
		}
		s.logger.Error("panel backup failed", "client", s.clientIP(r), "error", err)
		writeError(w, http.StatusInternalServerError, "无法生成数据库备份，请检查面板磁盘空间和日志")
		return
	}
	defer cleanup()

	file, err := os.Open(snapshotPath)
	if err != nil {
		s.logger.Error("panel backup open failed", "client", s.clientIP(r), "error", err)
		writeError(w, http.StatusInternalServerError, "无法读取数据库备份文件")
		return
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		s.logger.Error("panel backup stat failed", "client", s.clientIP(r), "error", err)
		writeError(w, http.StatusInternalServerError, "无法读取数据库备份文件")
		return
	}

	filename := fmt.Sprintf("portolan-backup-%s.db", time.Now().UTC().Format("20060102-150405Z"))
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)

	written, copyErr := io.Copy(w, file)
	if copyErr != nil {
		s.logger.Warn("panel backup stream interrupted", "filename", filename, "bytes", written, "client", s.clientIP(r), "error", copyErr)
		return
	}
	s.logger.Info("panel backup exported", "filename", filename, "bytes", written, "client", s.clientIP(r))
}
