package winbatch

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var ErrChanged = errors.New("文件、目录或修改时间发生变化")
var ErrUnsafe = errors.New("源目录、输出路径或文件类型不受支持")

type reader struct {
	ctx context.Context
	r   io.Reader
}

func (r reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func transfer(ctx context.Context, root *os.Root, p, dst string, info fs.FileInfo) (string, error) {
	in, err := root.Open(filepath.FromSlash(p))
	if err != nil {
		return "", err
	}
	defer in.Close()
	cur, err := in.Stat()
	if err != nil || !os.SameFile(info, cur) || !cur.Mode().IsRegular() {
		return "", ErrChanged
	}
	h := sha256.New()
	var w io.Writer = h
	var out *os.File
	if dst != "" {
		out, err = os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		w = io.MultiWriter(out, h)
	}
	n, err := io.Copy(w, reader{ctx, in})
	if out != nil {
		if err == nil {
			err = out.Sync()
		}
		err = errors.Join(err, out.Close())
	}
	if err != nil {
		return "", err
	}
	after, err := in.Stat()
	if err != nil || n != info.Size() || n != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return "", ErrChanged
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func safe(info fs.FileInfo) bool {
	return (info.IsDir() || info.Mode().IsRegular()) && !reparse(info)
}

func inventory(ctx context.Context, src, dst string, exclude fs.FileInfo) (time.Time, []Item, error) {
	base, err := os.Lstat(src)
	if err != nil || !base.IsDir() || !safe(base) {
		return time.Time{}, nil, ErrUnsafe
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return time.Time{}, nil, err
	}
	defer root.Close()
	var items []Item
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		if !validPath(p) {
			return ErrManifest
		}
		info, err := root.Lstat(filepath.FromSlash(p))
		if err != nil {
			return err
		}
		if !safe(info) || d.IsDir() != info.IsDir() || exclude != nil && os.SameFile(info, exclude) {
			return ErrUnsafe
		}
		e := Item{Path: p, Directory: info.IsDir(), Modified: info.ModTime().UTC()}
		target := ""
		if dst != "" {
			target = filepath.Join(dst, filepath.FromSlash(p))
		}
		if e.Directory {
			if target != "" {
				if err = os.Mkdir(target, 0700); err != nil {
					return err
				}
			}
		} else {
			e.Bytes = info.Size()
			e.SHA256, err = transfer(ctx, root, p, target, info)
			if err != nil {
				return err
			}
		}
		items = append(items, e)
		return nil
	})
	return base.ModTime().UTC(), items, err
}

// Inspect is also used before pulling a read-only SMB mount with rsync.
func Inspect(ctx context.Context, src, job, host, id string) (Manifest, error) {
	m := Manifest{Format: Format, Job: job, Host: host, ID: id, Started: time.Now().UTC()}
	var err error
	m.Modified, m.Items, err = inventory(ctx, src, "", nil)
	if err != nil {
		return m, err
	}
	return m, m.validate()
}

func (m Manifest) Check(ctx context.Context, src string) error {
	stamp, items, err := inventory(ctx, src, "", nil)
	if err != nil {
		return err
	}
	if stamp != m.Modified || !slices.Equal(items, m.Items) {
		return ErrChanged
	}
	return nil
}

func (m Manifest) Write(dir string) (string, error) {
	if err := m.validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(m)
	if err != nil || len(raw) > MaxManifest {
		return "", ErrManifest
	}
	f, err := os.OpenFile(filepath.Join(dir, "ready.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	return Hash(raw), errors.Join(err, f.Close())
}

// Compare resolved paths after expanding Windows short components. Using
// the same spelling on both sides also catches nested output via an alias.
func stageDirectory(path string) (string, error) {
	expanded, err := expandDirectory(path)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.EqualFold(real, expanded) {
		return "", ErrUnsafe
	}
	return real, nil
}

func stage(src, to string, fn func(string, string) error) error {
	if src == "" || to == "" {
		return ErrUnsafe
	}
	src, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	to, err = filepath.Abs(to)
	if err != nil {
		return err
	}
	src, err = stageDirectory(src)
	if err != nil {
		return ErrUnsafe
	}
	parent, err := stageDirectory(filepath.Dir(to))
	if err != nil {
		return ErrUnsafe
	}
	to = filepath.Join(parent, filepath.Base(to))
	rel, err := filepath.Rel(strings.ToUpper(src), strings.ToUpper(to))
	if err == nil && filepath.IsLocal(rel) {
		return ErrUnsafe
	}
	if _, err = os.Lstat(to); !errors.Is(err, os.ErrNotExist) {
		return ErrUnsafe
	}
	tmp, err := os.MkdirTemp(filepath.Dir(to), ".alink-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = fn(src, tmp); err != nil {
		return err
	}
	return publish(tmp, to)
}

func Collect(ctx context.Context, src, to, ticketFile string) (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(ticketFile)
	if err != nil || !info.Mode().IsRegular() || !safe(info) || info.Size() > 4096 {
		return "", ErrTicket
	}
	raw, err := os.ReadFile(ticketFile)
	var t Ticket
	now := time.Now().UTC()
	if err != nil || json.Unmarshal(raw, &t) != nil || !t.valid(now) || !strings.EqualFold(host, t.Host) || len(t.Seed) != ed25519.SeedSize {
		return "", ErrTicket
	}
	key := ed25519.NewKeyFromSeed(t.Seed)
	if !key.Public().(ed25519.PublicKey).Equal(t.Public) {
		return "", ErrTicket
	}
	var hash string
	err = stage(src, to, func(src, tmp string) error {
		files := filepath.Join(tmp, "files")
		if err := os.Mkdir(files, 0700); err != nil {
			return err
		}
		m := Manifest{Format: Format, Job: t.Job, Host: t.Host, ID: t.ID, Started: now}
		var err error
		m.Modified, m.Items, err = inventory(ctx, src, files, info)
		if err != nil {
			return err
		}
		if err = m.validate(); err != nil {
			return err
		}
		if err = m.Check(ctx, src); err != nil {
			return err
		}
		body, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if !t.valid(time.Now()) {
			return ErrTicket
		}
		m.Signature = ed25519.Sign(key, body)
		hash, err = m.Write(tmp)
		return err
	})
	return hash, err
}

// Restore pins the batch to the digest in the verified repository version.
// Staging timestamps are arbitrary. Apply the signed times from leaves to root.
func Restore(ctx context.Context, batch, to, expected string) error {
	return stage(batch, to, func(batch, tmp string) error {
		children, err := os.ReadDir(batch)
		if err != nil || len(children) != 2 {
			return ErrManifest
		}
		ready := filepath.Join(batch, "ready.json")
		info, err := os.Lstat(ready)
		if err != nil || !info.Mode().IsRegular() || !safe(info) || info.Size() > MaxManifest {
			return ErrManifest
		}
		raw, err := os.ReadFile(ready)
		if err != nil || Hash(raw) != expected {
			return ErrManifest
		}
		m, err := parse(raw)
		if err != nil {
			return err
		}
		_, items, err := inventory(ctx, filepath.Join(batch, "files"), tmp, nil)
		if err != nil {
			return err
		}
		if len(items) != len(m.Items) {
			return ErrChanged
		}
		for i := len(items) - 1; i >= 0; i-- {
			e := m.Items[i]
			items[i].Modified = e.Modified
			if items[i] != e {
				return ErrChanged
			}
			if err = os.Chtimes(filepath.Join(tmp, filepath.FromSlash(e.Path)), e.Modified, e.Modified); err != nil {
				return err
			}
		}
		if err = os.Chtimes(tmp, m.Modified, m.Modified); err != nil {
			return err
		}
		return m.Check(ctx, tmp)
	})
}
