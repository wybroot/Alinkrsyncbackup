package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type ReviewIssue struct {
	Index       int
	Path        string
	Kinds       []string
	Recoverable bool
}

type RestoreReview struct {
	Indexed                                                 bool `json:",omitempty"`
	Expected, Checked, Matched, Skipped, Extra, Differences int
	VerifiedFiles                                           int
	VerifiedBytes                                           int64
	Counts                                                  map[string]int
	Issues                                                  []ReviewIssue
}

type IssueSink func([]ReviewIssue) error

func (r *RestoreReview) issue(sink IssueSink, path string, regular bool, kinds ...string) error {
	r.Differences++
	for _, kind := range kinds {
		r.Counts[kind]++
	}
	if !utf8.ValidString(path) {
		path = strconv.Quote(path)
		regular = false
	}
	r.Issues = append(r.Issues, ReviewIssue{r.Differences - 1, path, kinds, regular && validRelative(path)})
	if sink != nil && len(r.Issues) >= 100 {
		return r.flushIssues(sink)
	}
	return nil
}

func (r *RestoreReview) flushIssues(sink IssueSink) error {
	if sink == nil || len(r.Issues) == 0 {
		return nil
	}
	if err := sink(r.Issues); err != nil {
		return err
	}
	r.Issues = []ReviewIssue{}
	return nil
}

// Inspect only the original selection. Follow neither substituted links nor
// unexpected directories. All descendants are opened relative to held dirfds.
func (s *Store) ReviewRestore(ctx context.Context, point ReplicaPoint, d Destination, run string, paths []string, progress func(int, int), sink IssueSink) (RestoreReview, error) {
	var empty RestoreReview
	if !idPattern.MatchString(run) || !d.Isolated || d.Host != "" || d.Original != "" || s.ValidateDestination(d) != nil || point.Target.CheckPaths(d.Root, d.Work) != nil {
		return empty, errors.New("隔离恢复目录无效")
	}
	root, err := openArchiveDir(unix.AT_FDCWD, d.Root)
	if err != nil {
		return empty, ErrArchiveDestination
	}
	defer unix.Close(root)
	name := "archive-" + run
	fd, err := openArchiveDir(root, name)
	if err != nil {
		return empty, err
	}
	defer unix.Close(fd)
	var start, end unix.Stat_t
	if err = unix.Fstat(fd, &start); err != nil {
		return empty, err
	}
	entries, err := s.replicaEntries(ctx, point)
	if err != nil {
		return empty, err
	}
	if paths != nil && !ValidArchivePaths(paths) {
		return empty, ErrReplicaVerify
	}
	selected, err := selectEntries(entries, "", paths)
	if err != nil || len(selected) == 0 || len(paths) > 100 && !exactRegularFiles(selected, paths) {
		return empty, ErrReplicaVerify
	}
	result, err := reviewTree(ctx, fd, selected, progress, sink)
	if err != nil {
		return empty, err
	}
	if s.ValidateDestination(d) != nil || !archiveRootCurrent(root, d.Root) {
		return empty, ErrArchiveDestination
	}
	if unix.Fstatat(root, name, &end, unix.AT_SYMLINK_NOFOLLOW) != nil || end.Dev != start.Dev || end.Ino != start.Ino || end.Ctim != start.Ctim {
		return empty, ErrReviewChanged
	}
	return result, nil
}

func openArchiveDir(parent int, name string) (int, error) {
	return unix.Openat(parent, name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
}

func reviewTree(ctx context.Context, root int, entries []Entry, progress func(int, int), sink IssueSink) (RestoreReview, error) {
	r := RestoreReview{Indexed: sink != nil, Expected: len(entries), Counts: map[string]int{}, Issues: []ReviewIssue{}}
	expected := make(map[string]int, len(entries))
	observed := make([]reviewStamp, len(entries))
	for i := range entries {
		expected[string(entries[i].Path)] = i
	}
	if progress != nil {
		progress(0, r.Expected)
	}
	var walk func(int, string) error
	walk = func(parent int, prefix string) error {
		fd, err := openArchiveDir(parent, ".")
		if err != nil {
			return err
		}
		dir := os.NewFile(uintptr(fd), "review")
		defer dir.Close()
		for {
			names, err := dir.Readdirnames(128)
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			for _, name := range names {
				if err = ctx.Err(); err != nil {
					return err
				}
				path := prefix + name
				i, ok := expected[path]
				if !ok {
					r.Extra++
					if err := r.issue(sink, path, false, "extra"); err != nil {
						return err
					}
					continue
				}
				delete(expected, path)
				e := &entries[i]
				regular := e.Mode&unix.S_IFMT == unix.S_IFREG
				kinds, err := r.inspectRestored(ctx, fd, name, e, &observed[i], func(child int) error { return walk(child, path+"/") })
				if err != nil {
					return err
				}
				if len(kinds) > 0 {
					if err := r.issue(sink, path, regular, kinds...); err != nil {
						return err
					}
				} else {
					r.Matched++
				}
				r.Checked++
				if progress != nil {
					progress(r.Checked, r.Expected)
				}
			}
		}
	}
	if err := walk(root, ""); err != nil {
		return r, err
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if _, missing := expected[string(e.Path)]; !missing {
			continue
		}
		r.Checked++
		if e.Mode&unix.S_IFMT == unix.S_IFLNK && unsafeRestoreLink(string(e.Link)) {
			r.Skipped++
			continue
		}
		if err := r.issue(sink, string(e.Path), e.Mode&unix.S_IFMT == unix.S_IFREG, "missing"); err != nil {
			return r, err
		}
	}
	if progress != nil {
		progress(r.Checked, r.Expected)
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	if err := r.flushIssues(sink); err != nil {
		return r, err
	}
	// Hashing and saving issues can take a long time. Check the objects
	// again after the last callback, without opening links or rereading data.
	for i, stamp := range observed {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if stamp.mode == 0 {
			continue // Missing entry. Its parent is checked separately.
		}
		if !stamp.current(root, string(entries[i].Path)) {
			return r, ErrReviewChanged
		}
	}
	return r, ctx.Err()
}

var ErrReviewChanged = errors.New("复查期间文件或目录发生变化，请暂停写入后重新复查")

type reviewStamp struct {
	dev, ino           uint64
	ctime, mtime, size int64
	mode, uid, gid     uint32
}

func stampRestored(st *unix.Stat_t) reviewStamp {
	return reviewStamp{uint64(st.Dev), st.Ino, st.Ctim.Nano(), st.Mtim.Nano(), st.Size, st.Mode, st.Uid, st.Gid}
}

func (stamp reviewStamp) current(root int, path string) bool {
	fd, err := beneath(root, path, unix.O_PATH|unix.O_NOFOLLOW)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && stampRestored(&st) == stamp
}

func unsafeRestoreLink(link string) bool {
	return !filepath.IsLocal(link) || strings.Contains("/"+link+"/", "/../")
}

func (r *RestoreReview) inspectRestored(ctx context.Context, fd int, name string, e *Entry, observed *reviewStamp, walk func(int) error) ([]string, error) {
	var st, after unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	*observed = stampRestored(&st)
	kind := e.Mode & unix.S_IFMT
	if st.Mode&unix.S_IFMT != kind {
		return []string{"type"}, nil
	}
	var kinds []string
	if st.Mode&07777 != e.Mode&07777 {
		kinds = append(kinds, "mode")
	}
	if st.Uid != e.UID || st.Gid != e.GID {
		kinds = append(kinds, "owner")
	}
	if st.Mtim.Nano() != e.MtimeNS {
		kinds = append(kinds, "mtime")
	}
	switch kind {
	case unix.S_IFDIR:
		child, err := openArchiveDir(fd, name)
		if err != nil {
			return nil, err
		}
		err = walk(child)
		unix.Close(child)
		if err != nil {
			return nil, err
		}
	case unix.S_IFLNK:
		buf := make([]byte, len(e.Link)+1)
		n, err := unix.Readlinkat(fd, name, buf)
		if err != nil {
			return nil, err
		}
		if unsafeRestoreLink(string(e.Link)) || string(buf[:n]) != string(e.Link) {
			kinds = append(kinds, "link")
		}
	case unix.S_IFREG:
		if st.Size != e.Size {
			kinds = append(kinds, "size")
			break
		}
		f, err := unix.Openat(fd, name, unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		file := os.NewFile(uintptr(f), "review")
		defer file.Close()
		if unix.Fstat(f, &after) != nil || stampRestored(&after) != *observed {
			return nil, ErrReviewChanged
		}
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(readbackReader{ctx, file}, e.Size))
		if err != nil {
			return nil, err
		}
		if n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
			kinds = append(kinds, "content")
		} else {
			r.VerifiedBytes += n
			r.VerifiedFiles++
		}
	default:
		return nil, ErrReplicaVerify
	}
	if unix.Fstatat(fd, name, &after, unix.AT_SYMLINK_NOFOLLOW) != nil || stampRestored(&after) != *observed {
		return nil, ErrReviewChanged
	}
	return kinds, nil
}
