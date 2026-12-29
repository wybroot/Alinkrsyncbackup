package backup

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type ArchivePoint struct {
	ID, Job, Started, Digest, State string
	Entries                         int
	Bytes                           int64
}

type Inventory struct {
	Repo, Pool  string
	Versions    []ArchivePoint
	Quarantined []string
}

// RecoveryConfig accepts either the separately saved public configuration or
// an authenticated control snapshot. No configured storage needs to be online.
func RecoveryConfig(file, key string) (Config, error) {
	c, err := readCopy(file, key)
	if err != nil {
		return Config{}, err
	}
	cfg := c.Config
	if !idPattern.MatchString(cfg.Repo) || len(cfg.Public) != ed25519.PublicKeySize || !filepath.IsAbs(cfg.Pool) {
		return Config{}, errors.New("可信仓库配置无效")
	}
	return cfg, nil
}

// walkNames consumes the current directory stream. Check mount identity
// on every batch, including EOF, before trusting the listing.
func (f *fileObjects) walkNames(visit func(string)) error {
	for {
		if err := f.check(); err != nil {
			return err
		}
		names, err := f.dir.Readdirnames(512)
		for _, name := range names {
			visit(name)
		}
		if errors.Is(err, io.EOF) {
			return f.check()
		}
		if err != nil {
			return err
		}
	}
}

func commitIDs(o objects) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	add := func(name string) {
		id, ok := strings.CutSuffix(name, ".commit")
		if ok && idPattern.MatchString(id) && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	switch x := o.(type) {
	case *fileObjects:
		if err := x.walkNames(add); err != nil {
			return nil, err
		}
	case *remoteObjects:
		raw, err := x.run("list", "", nil, 64<<20)
		if err != nil {
			return nil, err
		}
		for _, name := range strings.Split(string(raw), "\n") {
			add(strings.TrimSpace(name))
		}
	default:
		return nil, errors.New("无法枚举目标池")
	}
	sort.Strings(ids)
	return ids, nil
}

var ErrInventoryPartial = errors.New("部分副本未通过核验，请检查 Quarantined 中的版本")

func (t Target) Inventory(ctx context.Context, cfg Config, full bool) (Inventory, error) {
	var result Inventory
	o, err := t.open(ctx)
	if err != nil {
		return result, err
	}
	defer o.close()
	if err = checkID(o, t.ID); err != nil {
		return result, err
	}
	ids, err := commitIDs(o)
	if err != nil {
		return result, err
	}
	result = Inventory{Repo: cfg.Repo, Pool: t.ID, Versions: []ArchivePoint{}, Quarantined: []string{}}
	for _, id := range ids {
		if err = ctx.Err(); err != nil {
			return Inventory{}, err
		}
		r, e := readReceipt(o, t, cfg, id)
		if e != nil {
			result.Quarantined = append(result.Quarantined, id)
			continue
		}
		idx, e := readIndex(o, r, cfg, nil)
		if e != nil {
			result.Quarantined = append(result.Quarantined, id)
			continue
		}
		state := "signed"
		if full {
			reader := archiveReader{ctx: ctx, o: o, r: r, idx: idx}
			if e = reader.verify(); e != nil {
				result.Quarantined = append(result.Quarantined, id)
				continue
			}
			state = "verified"
		}
		v := idx.Source.Version
		result.Versions = append(result.Versions, ArchivePoint{v.ID, v.Job, v.Started, v.Digest, state, v.Entries, v.Bytes})
	}
	if err = ctx.Err(); err != nil {
		return Inventory{}, err
	}
	if err = checkID(o, t.ID); err != nil {
		return Inventory{}, err
	}
	sort.SliceStable(result.Versions, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, result.Versions[i].Started)
		b, _ := time.Parse(time.RFC3339Nano, result.Versions[j].Started)
		return a.After(b)
	})
	if len(result.Quarantined) > 0 {
		return result, ErrInventoryPartial
	}
	return result, nil
}
