package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func validRelative(p string) bool {
	return p != "." && filepath.IsLocal(p) && filepath.Clean(p) == p && !strings.ContainsRune(p, 0) && utf8.ValidString(p)
}

func (q Delivery) ValidSelection() bool {
	if q.Paths == nil {
		return q.Path == "" || validRelative(q.Path)
	}
	if q.Path != "" || len(q.Paths) == 0 || len(q.Paths) > 100 {
		return false
	}
	for _, p := range q.Paths {
		if !validRelative(p) {
			return false
		}
	}
	return true
}

// Preserve manifest order. Include ancestors for directory metadata, without
// selecting their other children. Every explicitly requested path must exist.
func selectEntries(entries []Entry, path string, paths []string) ([]Entry, error) {
	if path != "" {
		paths = []string{path}
	}
	if paths == nil {
		return entries, nil
	}
	wanted, parents := map[string]bool{}, map[string]bool{}
	for _, p := range paths {
		wanted[p] = false
		for dir := filepath.Dir(p); dir != "."; dir = filepath.Dir(dir) {
			parents[dir] = true
		}
	}
	var result []Entry
	for _, e := range entries {
		p := string(e.Path)
		_, exact := wanted[p]
		if exact {
			wanted[p] = true
		}
		include := exact || parents[p]
		for idx := strings.LastIndexByte(p, '/'); !include && idx >= 0; idx = strings.LastIndexByte(p[:idx], '/') {
			_, include = wanted[p[:idx]]
		}
		if include {
			result = append(result, e)
		}
	}
	for _, found := range wanted {
		if !found {
			return nil, errors.New("版本中找不到指定条目，请重新选择")
		}
	}
	return result, nil
}

type manifestIndex struct {
	mu      sync.Mutex
	recent  []indexedManifest
	loading chan struct{}
}
type indexedManifest struct {
	digest  string
	entries []Entry
	hidden  int
}

// Retain at least the current comparison pair. Smaller manifests share
// the remaining budget so concurrent readers can reuse their parsed pages.
const maxCachedManifests = 8
const maxCachedEntries = 200000

func (cache *manifestIndex) remember(index indexedManifest) {
	cache.recent = append(cache.recent, indexedManifest{})
	copy(cache.recent[1:], cache.recent)
	cache.recent[0] = index
	total := 0
	for i, item := range cache.recent {
		total += cap(item.entries)
		if i >= 2 && (i >= maxCachedManifests || total > maxCachedEntries) {
			clear(cache.recent[i:])
			cache.recent = cache.recent[:i]
			return
		}
	}
}

// Recheck the signed snapshot and on-disk digest on every page, including
// cache hits. Parsed entries are immutable and shared by concurrent readers.
func (s *Store) indexed(ctx context.Context, q Delivery) (indexedManifest, Version, error) {
	var index indexedManifest
	if err := ctx.Err(); err != nil {
		return index, Version{}, err
	}
	if !idPattern.MatchString(q.Version) {
		return index, Version{}, errors.New("无效版本")
	}
	if err := s.checkPrimary(s.location(q.Version)); err != nil {
		return index, Version{}, err
	}
	v, err := s.recordContext(ctx, s.version(q.Version), q.Version)
	if ctx.Err() != nil {
		return index, Version{}, ctx.Err()
	}
	if err != nil || v.Job != q.Job || v.Digest != q.Digest {
		return index, Version{}, errors.New("版本签名无效")
	}
	index, err = s.browse.load(ctx, filepath.Join(s.version(q.Version), "manifest.jsonl"), v.Digest)
	return index, v, err
}

// A version may have gone offline, failed verification or been retired
// while reading the other manifest. Keep identity out of the digest cache:
// different versions can legitimately have identical manifests.
func (s *Store) checkBrowse(ctx context.Context, versions ...Version) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, v := range versions {
		if err := s.checkPrimary(v.Primary); err != nil {
			return err
		}
	}
	return s.checkDeliveryIndex(ctx, versions...)
}

// Limit cold decodes to one per store without blocking cache hits. A waiter
// can leave immediately when its HTTP request goes away.
func (cache *manifestIndex) load(ctx context.Context, path, digest string) (indexedManifest, error) {
	for {
		if err := ctx.Err(); err != nil {
			return indexedManifest{}, err
		}
		cache.mu.Lock()
		for i, item := range cache.recent {
			if item.digest == digest {
				copy(cache.recent[1:i+1], cache.recent[:i])
				cache.recent[0] = item
				cache.mu.Unlock()
				return item, nil
			}
		}
		if done := cache.loading; done != nil {
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return indexedManifest{}, ctx.Err()
			case <-done:
				continue
			}
		}
		cache.loading = make(chan struct{})
		cache.mu.Unlock()

		index, err := decodeIndex(ctx, path, digest)
		cache.mu.Lock()
		if err == nil {
			cache.remember(index)
		}
		close(cache.loading)
		cache.loading = nil
		cache.mu.Unlock()
		return index, err
	}
}

// Hash the bytes actually decoded as well as checking the signed record
// above. Never cache a partial manifest or one replaced between reads.
func decodeIndex(ctx context.Context, path, digest string) (indexedManifest, error) {
	f, err := openRegular(path)
	if err != nil {
		return indexedManifest{}, err
	}
	defer f.Close()
	sum := sha256.New()
	dec := json.NewDecoder(io.TeeReader(readbackReader{ctx, f}, sum))
	index := indexedManifest{digest: digest}
	for {
		var e Entry
		err := dec.Decode(&e)
		if err == io.EOF {
			break
		}
		if err != nil {
			return indexedManifest{}, err
		}
		if !utf8.Valid(e.Path) {
			index.hidden++
			continue
		}
		index.entries = append(index.entries, e)
	}
	if err := ctx.Err(); err != nil {
		return indexedManifest{}, err
	}
	if hex.EncodeToString(sum.Sum(nil)) != digest {
		return indexedManifest{}, errors.New("清单摘要不符")
	}
	return index, nil
}

type Matches struct {
	Names []string
	Next  int
}

func (s *Store) Browse(ctx context.Context, q Delivery, offset int) (Matches, error) {
	page := Matches{Names: []string{}}
	if offset < 0 {
		return page, errors.New("无效页码")
	}
	index, v, err := s.indexed(ctx, q)
	if err != nil {
		return page, err
	}
	for n := offset; n < len(index.entries); n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return Matches{}, ctx.Err()
		}
		name := string(index.entries[n].Path)
		if !strings.Contains(name, q.Path) {
			continue
		}
		if len(page.Names) == 100 {
			page.Next = n
			break
		}
		page.Names = append(page.Names, name)
	}
	if err := s.checkBrowse(ctx, v); err != nil {
		return Matches{}, err
	}
	return page, nil
}

type FileItem struct {
	Path, Kind, Change string
	SHA256             string `json:",omitempty"`
	MatchedPath        string `json:",omitempty"`
	Bytes, Modified    int64
	Attributes         FileAttributes
	Previous           *FileAttributes `json:",omitempty"`
}

type FileAttributes struct {
	Permissions string
	UID, GID    uint32
	ModifiedUTC string
}

func fileAttributes(e Entry) FileAttributes {
	return FileAttributes{Permissions: fmt.Sprintf("%04o", e.Mode&07777), UID: e.UID, GID: e.GID, ModifiedUTC: time.Unix(0, e.MtimeNS).UTC().Format(time.RFC3339Nano)}
}

type FilePage struct {
	Items        []FileItem
	Counts       map[string]int `json:",omitempty"`
	Next, Hidden int
}

func entryDifference(current, base Entry) string {
	switch {
	case current.Mode&unix.S_IFMT != base.Mode&unix.S_IFMT:
		return "type"
	case current.Size != base.Size || current.SHA256 != base.SHA256 || !bytes.Equal(current.Link, base.Link):
		return "content"
	case current.Mode != base.Mode || current.UID != base.UID || current.GID != base.GID || current.MtimeNS != base.MtimeNS:
		return "metadata"
	}
	return ""
}

// Lookup resolves a single path, even when many similar names precede it.
func (s *Store) Lookup(ctx context.Context, q Delivery) (FilePage, error) {
	var page FilePage
	if !validRelative(q.Path) {
		return page, errors.New("无效路径")
	}
	index, v, err := s.indexed(ctx, q)
	if err != nil {
		return page, err
	}
	if err := s.checkBrowse(ctx, v); err != nil {
		return page, err
	}
	path := []byte(q.Path)
	n, found := findEntry(index.entries, path)
	if !found {
		return page, errors.New("版本中找不到指定条目")
	}
	return FilePage{Items: []FileItem{primaryFileItem(index.entries[n], "")}, Hidden: index.hidden}, nil
}

// Explore lists one directory, searches all paths, or merges two sorted
// manifests to show changes from base to q. Deleted paths are display-only.
func (s *Store) Explore(ctx context.Context, q Delivery, base *Delivery, dir string, offset int) (FilePage, error) {
	return s.ExploreFiltered(ctx, q, base, dir, "", offset)
}

func (s *Store) ExploreFiltered(ctx context.Context, q Delivery, base *Delivery, dir, filter string, offset int) (FilePage, error) {
	page := FilePage{Items: []FileItem{}}
	if offset < 0 || filter != "" && (base == nil || !ValidChangeFilter(filter)) || dir != "" && (!validRelative(dir) || q.Path != "" || base != nil) {
		return page, errors.New("无效目录或页码")
	}
	current, v, err := s.indexed(ctx, q)
	if err != nil {
		return page, err
	}
	versions := []Version{v}
	var old indexedManifest
	if base != nil {
		if base.Job != q.Job || base.Version == q.Version {
			return page, errors.New("请选择同一任务的不同版本")
		}
		old, v, err = s.indexed(ctx, *base)
		if err != nil {
			return page, err
		}
		versions = append(versions, v)
	}
	page, err = filePage(ctx, current, old, base != nil, q.Path, dir, filter, offset, primaryFileItem)
	if err != nil {
		return FilePage{}, err
	}
	if err := s.checkBrowse(ctx, versions...); err != nil {
		return FilePage{}, err
	}
	return page, nil
}

func filePage(ctx context.Context, current, old indexedManifest, compare bool, query, dir, filter string, offset int, makeItem func(Entry, string) FileItem) (FilePage, error) {
	page := FilePage{Items: []FileItem{}}
	page.Hidden = current.hidden + old.hidden
	if compare {
		var err error
		page.Counts, page.Next, err = changePage(ctx, current, old, query, filter, offset, func(e, previous Entry, change, matched string) {
			item := makeItem(e, change)
			item.MatchedPath = matched
			if change != "deleted" && change != "added" {
				prior := fileAttributes(previous)
				if prior != item.Attributes {
					item.Previous = &prior
				}
			}
			page.Items = append(page.Items, item)
		})
		if err != nil {
			return FilePage{}, err
		}
		return page, nil
	}
	seen := 0
	for i, e := range current.entries {
		if i%1024 == 0 && ctx.Err() != nil {
			return FilePage{}, ctx.Err()
		}
		path := string(e.Path)
		if query == "" {
			parent := ""
			if n := strings.LastIndexByte(path, '/'); n >= 0 {
				parent = path[:n]
			}
			if parent != dir {
				continue
			}
		} else if !strings.Contains(path, query) {
			continue
		}
		if len(page.Items) == 100 {
			page.Next = seen
			break
		}
		if seen >= offset {
			page.Items = append(page.Items, makeItem(e, ""))
		}
		seen++
	}
	if err := ctx.Err(); err != nil {
		return FilePage{}, err
	}
	return page, nil
}

// Bind browser downloads to the signed entry selected before the transfer.
// Deleted entries must be opened in their original version first.
func primaryFileItem(e Entry, change string) FileItem {
	item := fileItem(e, change)
	if change != "deleted" && e.Mode&unix.S_IFMT == unix.S_IFREG {
		item.SHA256 = e.SHA256
	}
	return item
}

func fileItem(e Entry, change string) FileItem {
	kind := "file"
	switch e.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		kind = "dir"
	case unix.S_IFLNK:
		kind = "link"
	}
	return FileItem{Attributes: fileAttributes(e), Path: string(e.Path), Kind: kind, Change: change, Bytes: e.Size, Modified: e.MtimeNS / 1e6}
}

func changeCounts() map[string]int {
	return map[string]int{"added": 0, "deleted": 0, "type": 0, "content": 0, "metadata": 0}
}

func ValidChangeFilter(filter string) bool {
	_, ok := changeCounts()[filter]
	return filter == "" || ok
}

// Count all visible matches for the path query. Only materialize one page of
// the selected change kind, even when the result spans many pages.
func changePage(ctx context.Context, current, old indexedManifest, query, filter string, offset int, emit func(Entry, Entry, string, string)) (map[string]int, int, error) {
	type result struct {
		entry, previous Entry
		kind            string
	}
	var page []result
	counts := changeCounts()
	seen, next := 0, 0
	err := visitEntries(ctx, current, old, func(e, previous Entry, change string) {
		if !strings.Contains(string(e.Path), query) {
			return
		}
		counts[change]++
		if filter != "" && change != filter {
			return
		}
		seen++
		if seen > offset {
			if seen-offset <= 100 {
				page = append(page, result{e, previous, change})
			} else {
				next = offset + 100
			}
		}
	})
	if err != nil {
		return nil, 0, err
	}
	// Only index content keys for visible rows. Check uniqueness across
	// both complete manifests, including unchanged and off-page copies.
	matches := make(map[contentKey]*contentMatch)
	if current.hidden+old.hidden == 0 {
		for _, r := range page {
			if (r.kind == "added" || r.kind == "deleted") && matchable(r.entry) {
				matches[keyFor(r.entry)] = new(contentMatch)
			}
		}
	}
	if len(matches) > 0 {
		for side, entries := range [][]Entry{old.entries, current.entries} {
			for i, e := range entries {
				if i%1024 == 0 && ctx.Err() != nil {
					return nil, 0, ctx.Err()
				}
				if !matchable(e) {
					continue
				}
				if m := matches[keyFor(e)]; m != nil {
					m.count[side]++
					if m.count[side] == 1 {
						m.paths[side] = e.Path
					}
				}
			}
		}
	}
	for _, r := range page {
		matched := ""
		if m := matches[keyFor(r.entry)]; m != nil && m.count == [2]int{1, 1} {
			switch r.kind {
			case "added":
				if !containsEntry(current.entries, m.paths[0]) {
					matched = string(m.paths[0])
				}
			case "deleted":
				if !containsEntry(old.entries, m.paths[1]) {
					matched = string(m.paths[1])
				}
			}
		}
		emit(r.entry, r.previous, r.kind, matched)
	}
	return counts, next, ctx.Err()
}

type contentKey struct {
	digest string
	size   int64
}
type contentMatch struct {
	count [2]int
	paths [2][]byte
}

func keyFor(e Entry) contentKey { return contentKey{e.SHA256, e.Size} }
func matchable(e Entry) bool {
	return e.Mode&unix.S_IFMT == unix.S_IFREG && e.Size > 0 && e.SHA256 != ""
}
func containsEntry(entries []Entry, path []byte) bool {
	_, ok := findEntry(entries, path)
	return ok
}
func findEntry(entries []Entry, path []byte) (int, bool) {
	n := sort.Search(len(entries), func(i int) bool { return bytes.Compare(entries[i].Path, path) >= 0 })
	return n, n < len(entries) && bytes.Equal(entries[n].Path, path)
}

// Both primary and replica views use the same ordered manifest merge.
func visitEntries(ctx context.Context, current, old indexedManifest, visit func(Entry, Entry, string)) error {
	a, b := current.entries, old.entries
	for n := 0; len(a)+len(b) > 0; n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		var e, previous Entry
		change := ""
		switch {
		case len(a) == 0 || len(b) > 0 && bytes.Compare(a[0].Path, b[0].Path) > 0:
			e, b, change = b[0], b[1:], "deleted"
		case len(b) == 0 || bytes.Compare(a[0].Path, b[0].Path) < 0:
			e, a, change = a[0], a[1:], "added"
		default:
			previous = b[0]
			e, change = a[0], entryDifference(a[0], b[0])
			a, b = a[1:], b[1:]
			if change == "" {
				continue
			}
		}
		visit(e, previous, change)
	}
	return ctx.Err()
}
