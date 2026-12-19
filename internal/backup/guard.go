package backup

import "fmt"

// Compare raw path bytes and file digests. Metadata-only changes do not count.
func changeWarning(previous, current []Entry, checkRewrite bool) (string, bool) {
	if len(previous) == 0 {
		return "", false
	}
	if len(current) == 0 {
		return "来源变空", true
	}
	if len(previous) < 100 {
		return "", false
	}
	byPath := make(map[string]string, len(current))
	for _, entry := range current {
		byPath[string(entry.Path)] = entry.SHA256
	}
	files, changed, missing := 0, 0, 0
	for _, entry := range previous {
		sum, ok := byPath[string(entry.Path)]
		if !ok {
			missing++
		}
		if entry.SHA256 != "" {
			files++
			if ok && sum != "" && sum != entry.SHA256 {
				changed++
			}
		}
	}
	if missing*10 > len(previous)*3 {
		return fmt.Sprintf("缺少 %d/%d 项", missing, len(previous)), true
	}
	if checkRewrite && files >= 100 && changed*10 >= files*8 {
		return fmt.Sprintf("同路径文件内容变化 %d/%d 份", changed, files), false
	}
	return "", false
}

// Keep the last verified baseline even after later successful backups clear
// the regular backup alarm. Never shorten an existing minimum hold.
func (s *Store) freezeBaseline(job, id, message string) error {
	return s.db.Transaction(func() error {
		if err := s.db.Exec("UPDATE protection SET locked=1,expires=0 WHERE id=?", id); err != nil {
			return err
		}
		if err := s.db.Exec(`INSERT INTO version_guards(id,warning,revision) VALUES(?,?,?)
 ON CONFLICT(id) DO UPDATE SET warning=excluded.warning,revision=excluded.revision`, id, message, newID()); err != nil {
			return err
		}
		if err := Alarm(s.db, job, "anomaly", message+"，已锁定上次版本并冻结清理，请复核"); err != nil {
			return err
		}
		return s.db.Exec("INSERT INTO audit(action,version,result) VALUES('auto-lock',?,?)", id, message)
	})
}
