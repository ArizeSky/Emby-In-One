package backend

import (
	"context"
	"errors"
	"net/http"
	"os"
)

const idResetJob = "id-reset"

var errRestartPending = errors.New("已有等待重启的重置或恢复，请先重启或取消")

// Called while holding the job slot lock so a fast competing job cannot
// publish a pending operation between the check and reservation.
func (s *backupService) checkPending(kind string) error {
	if kind != "apply" && kind != idResetJob {
		return nil
	}
	area := s.area()
	state, err := area.loadReset()
	if err != nil {
		return errors.New("无法读取重置状态，请清除后重试")
	}
	if state != nil && state.Phase == restorePending {
		return errRestartPending
	}
	if kind == idResetJob {
		restore, err := area.load()
		if err != nil {
			return errors.New("无法读取恢复状态")
		}
		if restore != nil && restore.Phase == restorePending {
			return errRestartPending
		}
	}
	return nil
}

func (s *backupService) handleIDReset(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.job != nil && s.job.Running {
			backupError(w, 409, errBackupBusy)
			return
		}
		if err := os.Remove(s.area().resetPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			backupError(w, 503, errors.New("清除重置状态失败"))
			return
		}
		if s.job != nil && s.job.Kind == idResetJob {
			s.job = nil
		}
		writeJSON(w, 200, map[string]bool{"success": true})
		return
	}
	if s.app.IDStore == nil || s.app.IDStore.DB() == nil {
		backupError(w, 503, errors.New("映射数据库不可用"))
		return
	}
	db := s.app.IDStore.DB()
	if r.Method == http.MethodPost {
		if db.withReadLock(func() error { return nil }) != nil {
			backupError(w, 503, errors.New("映射数据库不可用"))
			return
		}
		job, err := s.start(idResetJob, s.prepareIDReset)
		backupStarted(w, job, err)
		return
	}
	var plan *resetPlan
	err := db.withReadLock(func() error {
		var err error
		plan, err = planIDReset(db)
		return err
	})
	if err != nil {
		backupError(w, 503, errors.New("无法读取映射或用户记录"))
		return
	}
	s.mu.Lock()
	var job any
	if j := s.job; j != nil && j.Kind == idResetJob {
		job = map[string]any{"id": j.ID, "phase": j.Phase, "running": j.Running, "error": j.Error}
	}
	last, err := s.area().loadReset()
	s.mu.Unlock()
	if err != nil {
		last = &idResetState{Phase: restoreFailed, Message: "无法读取重置状态，请清除后重试"}
	}
	writeJSON(w, 200, map[string]any{"records": plan.records, "unmatched": plan.unmatched, "mappings": plan.mappings, "canRestart": s.app.canRestart(), "last": last, "job": job})
}

func (s *backupService) prepareIDReset(ctx context.Context) error {
	s.app.Logger.Infof("开始重置前自动备份")
	if _, err := s.run(ctx, s.store.settings(), backupKindPreReset, []string{backupTargetLocal}); err != nil {
		s.app.Logger.Warnf("重置前自动备份失败：%v", err)
		return errors.New("重置前自动备份失败，未做任何改动")
	}
	s.phase("正在准备重启")
	s.app.adminMutationMu.Lock()
	defer s.app.adminMutationMu.Unlock()
	name := s.store.state().Results[backupTargetLocal].Name
	if err := s.area().saveReset(idResetState{Phase: restorePending, Backup: name}); err != nil {
		return errors.New("保存重置任务失败，未做任何改动")
	}
	if s.app.canRestart() {
		s.app.requestRestart("to reset ID mappings")
	}
	return nil
}
