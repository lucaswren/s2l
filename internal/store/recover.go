package store

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/lucaswren/s2l/internal/model"
)

// A malformed primary must not prevent access to the management UI when a valid
// backup exists. Preserve the original privately and recover with all tunnels
// stopped; never automatically activate credentials from an older snapshot.
func (s *Store) recoverCorruptState(original []byte) error {
	if len(original) > maxBackupBytes {
		return fmt.Errorf("corrupt state exceeds safe recovery size limit")
	}
	dir, err := s.backupDir()
	if err != nil {
		return err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	names := []string{}
	for _, f := range files {
		if backupName.MatchString(f.Name()) {
			names = append(names, f.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return backupOlder(names[j], names[i]) })
	var target model.AppState
	found := false
	for _, id := range names {
		candidate, readErr := s.ReadBackup(id)
		if readErr != nil {
			continue
		}
		target, err = PrepareRestore(candidate.State)
		if err != nil {
			continue
		}
		found = true
		break
	}
	if !found {
		return fmt.Errorf("no restorable backup available")
	}
	if _, err = s.preservePrimary(dir, "corrupt-*.json", original); err != nil {
		return err
	}
	s.state = target
	if err = s.saveLocked(); err != nil {
		return err
	}
	s.recoveryNotice = "状态文件损坏，已从最近有效备份恢复节点与映射，全部映射保持停止。原损坏文件已在私有备份目录保留，请核对后按需启动。"
	// Bound preserved corrupt copies too. Never match unrelated files.
	paths, _ := filepath.Glob(filepath.Join(dir, "corrupt-*.json"))
	sort.Slice(paths, func(i, j int) bool {
		a, ea := os.Stat(paths[i])
		b, eb := os.Stat(paths[j])
		return ea == nil && (eb != nil || a.ModTime().Before(b.ModTime()))
	})
	for len(paths) > 3 {
		if err = os.Remove(paths[0]); err != nil {
			s.recoveryNotice += " 部分旧损坏副本未能清理，请检查备份目录权限。"
			break
		}
		paths = paths[1:]
	}
	return nil
}

func (s *Store) preservePrimary(dir, pattern string, original []byte) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		f.Close()
		if !keep {
			os.Remove(f.Name())
		}
	}()
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(original)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err = s.syncDirectory(dir); err != nil {
		return "", err
	}
	keep = true
	return f.Name(), nil
}
