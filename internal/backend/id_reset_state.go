package backend

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"
)

type idResetState struct {
	Phase     string    `json:"phase"`
	At        time.Time `json:"at"`
	Message   string    `json:"message"`
	Backup    string    `json:"backup"`
	Migrated  int       `json:"migrated"`
	Unmatched int       `json:"unmatched"`
}

func (r restoreArea) resetPath() string { return filepath.Join(r.dataDir, "id-reset.json") }
func (r restoreArea) loadReset() (*idResetState, error) {
	raw, err := os.ReadFile(r.resetPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state idResetState
	if err = json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	info, ok := parseBackupName(state.Backup)
	if !ok || info.Kind != backupKindPreReset || state.At.IsZero() || (state.Phase != restorePending && state.Phase != restoreDone && state.Phase != restoreFailed) {
		return nil, errors.New("重置状态无效")
	}
	return &state, nil
}

func (r restoreArea) saveReset(state idResetState) error {
	state.At = time.Now()
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(r.resetPath(), raw, PrivateFileMode())
}

func (r restoreArea) resetMappings(restored bool) {
	state, err := r.loadReset()
	if err != nil {
		log.Print("无法读取 ID 重置状态，跳过重置")
		return
	}
	if state == nil || state.Phase != restorePending {
		return
	}
	log.Print("开始重置 ID 映射")
	state.Phase = restoreFailed
	state.Message = "本次启动已恢复备份，未执行重置"
	if !restored {
		r.runReset(state)
	}
	log.Printf("ID 重置 %s，迁移 %d 条，无法对应 %d 条", state.Phase, state.Migrated, state.Unmatched)
	if r.saveReset(*state) != nil {
		log.Print("保存 ID 重置结果失败")
	}
}

func (r restoreArea) runReset(state *idResetState) {
	state.Message = "无法打开映射数据库"
	path := filepath.Join(r.dataDir, backupDatabaseName)
	// openSQLite would otherwise create a missing database.
	if _, err := os.Stat(path); err != nil {
		return
	}
	db, err := openSQLite(path)
	if err != nil {
		log.Printf("ID 重置无法打开数据库：%v", err)
		return
	}
	defer func() {
		if closeSQLite(db) != nil {
			log.Print("关闭重置数据库失败")
		}
	}()
	var plan *resetPlan
	state.Message = "无法读取映射或用户记录"
	err = db.withWriteTx(func() error {
		var err error
		plan, err = planIDReset(db)
		if err != nil {
			return err
		}
		state.Message = "无法写入新映射或用户记录"
		return plan.apply()
	})
	if err != nil {
		log.Printf("ID 重置已回滚：%v", err)
		return
	}
	state.Phase, state.Message = restoreDone, "重置完成"
	state.Migrated, state.Unmatched = plan.migrated, plan.unmatched
}
