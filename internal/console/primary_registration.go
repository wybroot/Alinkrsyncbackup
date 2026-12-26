package console

import (
	"alinkbackup/internal/backup"
	"alinkbackup/internal/catalog"
	"errors"
	"path/filepath"
)

// RegisterPrimary checks static configuration and resolved web connections.
// Unused remote paths belong to a separate filesystem namespace.
func RegisterPrimary(state, name, root, sources, targets, profiles, destinations string) error {
	return backup.AddPrimaryChecked(state, name, root, func(store *backup.Store) error {
		db, err := catalog.Open(filepath.Join(state, "catalog.db"), false)
		if err != nil {
			return err
		}
		defer db.Close()
		c := &Console{db: db, store: store, sources: map[string]backup.Source{}}
		if sources != "" {
			c.sources, err = loadSources(sources)
			if err != nil {
				return err
			}
		}
		if err = c.ConfigureStorage(targets, profiles); err != nil {
			return err
		}
		if err = c.ConfigureDestinations(destinations); err != nil {
			return err
		}
		proposed := backup.Target{Driver: "local", Root: root}
		for _, s := range c.sources {
			if proposed.CheckPaths(s.Local) != nil {
				return errors.New("主池不能与已配置的来源重叠")
			}
		}
		for _, t := range c.targets {
			if t.CheckPaths(root) != nil {
				return errors.New("主池不能与副本池重叠")
			}
		}
		for _, d := range c.destinations {
			if d.Host == "" && proposed.CheckPaths(d.Root, d.Work) != nil {
				return errors.New("主池不能与恢复目标或工作目录重叠")
			}
		}
		return nil
	})
}
