package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"

	"golang.org/x/sys/unix"
)

type ArchiveCheckItem struct {
	Path, Digest, State, Detail string
	Bytes                       int64
	offset                      int64
}

func checkSelection(files []Entry, paths []string) ([]ArchiveCheckItem, error) {
	if len(paths) == 0 || len(paths) > maxCheckFiles {
		return nil, ErrReplicaVerify
	}
	wanted := make(map[string]bool, len(paths))
	for _, path := range paths {
		if !validRelative(path) || wanted[path] {
			return nil, ErrReplicaVerify
		}
		wanted[path] = true
	}
	var offset int64
	var items []ArchiveCheckItem
	for _, e := range files {
		if e.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		if wanted[string(e.Path)] {
			items = append(items, ArchiveCheckItem{Path: string(e.Path), Digest: e.SHA256, Bytes: e.Size, State: "pending", offset: offset})
		}
		offset += e.Size
	}
	if len(items) != len(paths) {
		return nil, ErrReplicaVerify
	}
	return items, nil
}

func (s *Store) PreviewReplicaCheck(ctx context.Context, point ReplicaPoint, paths []string, recursive bool) (ArchiveCheckPlan, error) {
	var plan ArchiveCheckPlan
	files, err := s.replicaEntries(ctx, point)
	if err != nil {
		return plan, err
	}
	if recursive {
		paths, err = expandCheckPaths(files, paths, &plan)
		if err != nil {
			return plan, err
		}
	}
	plan.Items, err = checkSelection(files, paths)
	if err != nil {
		return plan, err
	}
	plan.estimate(point.Bytes)
	return plan, nil
}

func (a *archiveReader) checkFile(pos, size int64, digest string) string {
	if size < 0 || size > 0 && a.advanceTo(pos) != nil {
		return "分卷不可读或校验失败"
	}
	h := sha256.New()
	if _, err := io.CopyN(h, a, size); err != nil {
		return "分卷不可读或校验失败"
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return "文件 SHA-256 不一致"
	}
	return ""
}

// Rebuild offsets from the authenticated index. A bad part affects every
// selected file sharing it, but later parts can still be checked independently.
func (s *Store) CheckReplicaFiles(ctx context.Context, point ReplicaPoint, items []ArchiveCheckItem, progress func() error, onPart func(int64) error) error {
	t := point.Target
	if s.CheckTarget(t) != nil {
		return ErrReplicaVerify
	}
	raw, err := t.open(ctx)
	if err != nil {
		return ErrReplicaVerify
	}
	defer raw.close()
	o := pacedObjects(ctx, raw)
	r, idx, err := s.replicaIndex(o, point)
	if err != nil {
		return ErrReplicaVerify
	}
	paths := make([]string, len(items))
	for i, item := range items {
		paths[i] = item.Path
	}
	plan, err := checkSelection(idx.Files, paths)
	if err != nil {
		return err
	}
	for i, e := range plan {
		if e.Path != items[i].Path || e.Digest != items[i].Digest || e.Bytes != items[i].Bytes {
			return ErrReplicaVerify
		}
	}
	var progressErr error
	a := archiveReader{ctx: ctx, o: o, r: r, idx: idx}
	if onPart != nil {
		a.onPart = func(size int64) error {
			progressErr = onPart(size)
			return progressErr
		}
	}
	// An unreadable part may contain hundreds of small files. Remember the
	// failed part until we reach the next one, even across batch boundaries.
	var badPart int64 = -1
	for i, e := range plan {
		if err = ctx.Err(); err != nil {
			return err
		}
		detail := "分卷不可读或校验失败"
		if e.Bytes == 0 || e.offset/partSize != badPart {
			detail = a.checkFile(e.offset, e.Bytes, e.Digest)
			if detail != "" && a.done < e.offset+e.Bytes {
				badPart = a.done / partSize
			}
		}
		if progressErr != nil {
			return progressErr
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		items[i].State, items[i].Detail = "passed", detail
		if detail != "" {
			items[i].State = "failed"
		}
		if err = progress(); err != nil {
			return err
		}
	}
	if checkID(o, t.ID) != nil {
		return ErrReplicaVerify
	}
	return ctx.Err()
}
