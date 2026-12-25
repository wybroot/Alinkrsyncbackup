package backup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"syscall"
)

// []byte fields preserve non-UTF-8 Linux names and link targets via base64.
type Entry struct {
	Path           []byte
	Mode, UID, GID uint32
	MtimeNS        int64
	Size           int64
	SHA256         string
	Link           []byte
}
type Version struct {
	ID, Job, Repo, Started, Digest string
	Entries                        int
	Bytes                          int64
	Export                         *Batch `json:",omitempty"`
	Primary                        string `json:",omitempty"`
}
type commit struct {
	Version   Version
	Signature []byte
}

var fakeStat = regexp.MustCompile("^([0-7]+) 0,0 ([0-9]+):([0-9]+)$")

func attributes(path string, info fs.FileInfo) (Entry, error) {
	st := info.Sys().(*syscall.Stat_t)
	e := Entry{Mode: st.Mode, UID: st.Uid, GID: st.Gid, MtimeNS: info.ModTime().UnixNano()}
	var buf [128]byte
	n, err := unix.Lgetxattr(path, "user.rsync.%stat", buf[:])
	if errors.Is(err, unix.ENODATA) {
		return e, nil
	}
	if err != nil {
		return e, err
	}
	match := fakeStat.FindSubmatch(buf[:n])
	if match == nil {
		return e, errors.New("未知 fake-super 属性")
	}
	for i, field := range []*uint32{&e.Mode, &e.UID, &e.GID} {
		base := 10
		if i == 0 {
			base = 8
		}
		value, err := strconv.ParseUint(string(match[i+1]), base, 32)
		if err != nil {
			return e, err
		}
		*field = uint32(value)
	}
	if st.Mode&unix.S_IFMT != e.Mode&unix.S_IFMT && !(info.Mode().IsRegular() && e.Mode&unix.S_IFMT == unix.S_IFLNK) {
		return e, errors.New("逻辑类型与磁盘类型冲突")
	}
	return e, nil
}

func inspect(path string, info fs.FileInfo, flush bool, progress *scanProgress) (Entry, error) {
	e, err := attributes(path, info)
	if err != nil {
		return e, err
	}
	if info.IsDir() {
		return e, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(path)
		e.Link = []byte(link)
		return e, err
	}
	if !info.Mode().IsRegular() {
		return e, errors.New("不支持的文件类型")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return e, err
	}
	defer f.Close()
	if e.Mode&unix.S_IFMT == unix.S_IFLNK {
		e.Link, err = io.ReadAll(io.LimitReader(f, 4097))
		if err != nil {
			return e, err
		}
		if len(e.Link) == 0 || len(e.Link) > 4096 || bytes.IndexByte(e.Link, 0) >= 0 {
			return e, errors.New("非法链接文本")
		}
	} else {
		h := sha256.New()
		var out io.Writer = h
		if progress != nil {
			out = io.MultiWriter(h, progress)
		}
		e.Size, err = io.Copy(out, f)
		if err != nil {
			return e, err
		}
		e.SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	if flush {
		err = f.Sync()
	}
	return e, err
}

type scanProgress struct {
	ctx     context.Context
	version Version
	report  ProgressFunc
	done    int64
	count   int
}

func (p *scanProgress) Write(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	p.done += int64(len(b))
	p.report.emit("主池读回校验", p.done, p.count, p.version)
	return len(b), nil
}
func scan(ctx context.Context, tree string, flush bool) ([]Entry, error) {
	return scanTree(ctx, tree, flush, nil)
}
func scanTree(ctx context.Context, tree string, flush bool, progress *scanProgress) ([]Entry, error) {
	var entries []Entry
	var dirs []string
	err := filepath.WalkDir(tree, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() && flush {
			dirs = append(dirs, path)
		}
		if path == tree {
			if !d.IsDir() {
				return errors.New("无效的快照根目录")
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e, err := inspect(path, info, flush, progress)
		if err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		rel, err := filepath.Rel(tree, path)
		if err != nil {
			return err
		}
		e.Path = []byte(rel)
		entries = append(entries, e)
		if progress != nil {
			progress.count++
			progress.report.emit("主池读回校验", progress.done, progress.count, progress.version)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = syncDir(dirs[i]); err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].Path, entries[j].Path) < 0 })
	return entries, nil
}

func manifest(entries []Entry) ([]byte, error) {
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			return nil, err
		}
	}
	return data.Bytes(), nil
}
func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }
func message(v Version) []byte {
	b, _ := json.Marshal(v)
	return append([]byte("alinkbackup/commit/v1\x00"), b...)
}

func (s *Store) seal(dir string, v Version, entries []Entry) (Version, error) {
	data, err := manifest(entries)
	if err != nil {
		return v, err
	}
	v.Digest = digest(data)
	v.Entries = len(entries)
	for _, e := range entries {
		v.Bytes += e.Size
	}
	priv, err := s.signer()
	if err != nil {
		return v, err
	}
	record, err := json.Marshal(commit{v, ed25519.Sign(priv, message(v))})
	if err != nil {
		return v, err
	}
	if err = writeNew(filepath.Join(dir, "manifest.jsonl"), data); err != nil {
		return v, err
	}
	if err = writeNew(filepath.Join(dir, "commit.json"), record); err != nil {
		return v, err
	}
	return v, syncDir(dir)
}

func (s *Store) signer() (ed25519.PrivateKey, error) {
	seed, err := readRegular(filepath.Join(s.state, "signing.key"))
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("签名密钥长度错误")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	if !bytes.Equal(priv.Public().(ed25519.PublicKey), s.Public) {
		return nil, errors.New("签名密钥不匹配")
	}
	return priv, nil
}

func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("无效的元数据文件")
	}
	return f, nil
}

func readRegular(path string) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func (s *Store) record(dir, id string) (Version, error) {
	var c commit
	if err := checkDir(dir); err != nil {
		return Version{}, err
	}
	data, err := readRegular(filepath.Join(dir, "commit.json"))
	if err != nil {
		return Version{}, err
	}
	if err = json.Unmarshal(data, &c); err != nil {
		return Version{}, err
	}
	v := c.Version
	if v.Primary != s.location(id) || v.ID != id || v.Repo != s.Repo || !jobPattern.MatchString(v.Job) || !ed25519.Verify(s.Public, message(v), c.Signature) {
		return Version{}, errors.New("版本身份或签名错误")
	}
	// Check the entire manifest on every read, including browse cache hits.
	// Hash directly from the file so each request needs only a bounded buffer.
	manifestFile, err := openRegular(filepath.Join(dir, "manifest.jsonl"))
	if err != nil {
		return Version{}, err
	}
	defer manifestFile.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, manifestFile); err != nil {
		return Version{}, err
	}
	if hex.EncodeToString(sum.Sum(nil)) != v.Digest {
		return Version{}, errors.New("清单摘要错误")
	}
	return v, nil
}

func (s *Store) verifyTree(ctx context.Context, dir, id string) (Version, []Entry, error) {
	return s.verifyTreeProgress(ctx, dir, id, nil)
}
func (s *Store) verifyTreeProgress(ctx context.Context, dir, id string, report ProgressFunc) (Version, []Entry, error) {
	v, err := s.record(dir, id)
	if err != nil {
		return v, nil, err
	}
	var progress *scanProgress
	if report != nil {
		progress = &scanProgress{ctx: ctx, version: v, report: report}
	}
	entries, err := scanTree(ctx, filepath.Join(dir, "tree"), false, progress)
	if err != nil {
		return v, nil, err
	}
	data, err := manifest(entries)
	if err != nil {
		return v, nil, err
	}
	if digest(data) != v.Digest {
		return v, nil, errors.New("文件内容或属性与签名清单不一致")
	}
	return v, entries, nil
}
