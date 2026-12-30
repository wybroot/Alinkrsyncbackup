package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func archiveTarget(t *testing.T, s *Store) Target {
	t.Helper()
	dest := Target{Driver: "local", Root: t.TempDir()}
	report, err := dest.Probe(t.Context(), true, s.Pool)
	must(t, err)
	dest.ID = report.ID
	return dest
}

func TestIndependentArchive(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	data := bytes.Repeat([]byte("abc"), partSize/3+9)
	must(t, os.WriteFile(filepath.Join(src, "合同"), data, 0640))
	must(t, os.Mkdir(filepath.Join(src, "empty"), 0750))
	must(t, os.Symlink("keep", filepath.Join(src, "link")))
	must(t, os.WriteFile(filepath.Join(src, "zero"), nil, 0600))
	v := save(t, s, src)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("business B"), 0600))
	save(t, s, src)
	must(t, os.RemoveAll(src))
	var stages []string
	var meter StageProgress
	_, err := s.Replicate(t.Context(), target, v.ID, func(p CopyProgress) {
		stages = append(stages, p.Phase)
		line := meter.Update(p, time.Now())
		if p.Phase == "发布" {
			if _, e := os.Stat(filepath.Join(target.Root, v.ID+".commit")); !os.IsNotExist(e) {
				t.Fatal("expected publication to start before the receipt is written", e)
			}
			if line != "发布" {
				t.Errorf("publication has no byte count before commit, got %q", line)
			}
		}
	})
	must(t, err)
	if stages[0] != "读取源版本" || stages[len(stages)-1] != "发布" {
		t.Fatal(stages)
	}
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
	files, err := os.ReadDir(target.Root)
	must(t, err)
	if len(files) != 5 {
		t.Fatal("expected marker, commit, index, two parts", files)
	}
	trust := filepath.Join(t.TempDir(), "trusted")
	dataCfg, err := os.ReadFile(filepath.Join(s.state, "config.json"))
	must(t, err)
	must(t, os.WriteFile(trust, dataCfg, 0600))
	s.Close()
	must(t, os.Rename(s.Pool, s.Pool+".offline"))
	must(t, os.Rename(s.state, s.state+".offline"))
	dest := filepath.Join(t.TempDir(), "restore")
	report, err := target.ReadArchive(t.Context(), trust, v.ID, dest, false)
	must(t, err)
	if report.(RestoreResult).State != "succeeded" {
		t.Fatal(report)
	}
	for name, want := range map[string][]byte{"keep": []byte("keep"), "合同": data, "link": []byte("keep"), "zero": {}} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatal("bad restore", name)
		}
	}
	entries, err := scan(t.Context(), dest, false)
	must(t, err)
	manifestData, err := manifest(entries)
	must(t, err)
	if digest(manifestData) != v.Digest {
		t.Fatal("metadata mismatch")
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".bin") {
			must(t, os.WriteFile(filepath.Join(target.Root, f.Name()), []byte("bad"), 0600))
			break
		}
	}
	broken := filepath.Join(t.TempDir(), "out")
	if _, err = target.ReadArchive(t.Context(), trust, v.ID, broken, false); err == nil {
		t.Fatal("corrupt archive accepted")
	}
	if _, err = os.Lstat(broken); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial restore visible")
	}
}

type faulty struct {
	objects
	change          func(*archiveIndex)
	breakData, lost bool
}

func (f faulty) get(key string, limit int64) ([]byte, error) {
	data, err := f.objects.get(key, limit)
	if err == nil && f.change != nil && strings.HasSuffix(key, ".index") {
		var idx archiveIndex
		if err = json.Unmarshal(data, &idx); err != nil {
			return nil, err
		}
		f.change(&idx)
		return json.Marshal(idx)
	}
	if err == nil && f.breakData && strings.HasSuffix(key, ".bin") {
		data[0] ^= 1
	}
	return data, err
}
func (f faulty) put(key string, b []byte) error {
	err := f.objects.put(key, b)
	if f.lost && strings.HasSuffix(key, ".commit") && err == nil {
		return io.ErrUnexpectedEOF
	}
	return err
}
func TestRejectMismatchBeforePublication(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	prev := save(t, s, src)
	_, err := s.Replicate(t.Context(), target, prev.ID, nil)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(src, "keep"), []byte("A2"), 0600))
	v := save(t, s, src)
	_, entries, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	o, err := target.open(t.Context())
	must(t, err)
	defer o.close()
	for reason, change := range map[string]func(*archiveIndex){
		"缺失":   func(i *archiveIndex) { i.Files = nil },
		"多余":   func(i *archiveIndex) { i.Files = append(i.Files, i.Files[0]) },
		"权限":   func(i *archiveIndex) { i.Files[0].Mode ^= 1 },
		"属主":   func(i *archiveIndex) { i.Files[0].UID++ },
		"修改时间": func(i *archiveIndex) { i.Files[0].MtimeNS++ },
		"类型":   func(i *archiveIndex) { i.Files[0].Mode = 0 },
		"内容":   func(i *archiveIndex) { i.Files[0].SHA256 = "bad" },
		"分卷":   nil,
	} {
		bad := faulty{objects: o, change: change, breakData: change == nil}
		_, err = s.publishArchive(t.Context(), target, bad, ProbeResult{}, v, entries, nil)
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatal(reason, err)
		}
		if _, err = o.get(v.ID+".commit", 4096); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("mismatch published")
		}
	}
	_, err = target.ReadArchive(t.Context(), filepath.Join(s.state, "config.json"), prev.ID, "", false)
	must(t, err)
	_, err = s.publishArchive(t.Context(), target, faulty{objects: o, lost: true}, ProbeResult{}, v, entries, nil)
	must(t, err)
	_, err = s.Replicate(t.Context(), target, v.ID, nil)
	must(t, err)
}

func TestNASAndPoolIdentity(t *testing.T) {
	s, _ := setup(t)
	target := archiveTarget(t, s)
	if err := s.CheckTarget(Target{Driver: "local", Root: filepath.Join(s.Pool, "nested")}); err == nil {
		t.Fatal("nested pool")
	}
	target.ID = newID()
	if _, err := target.Probe(t.Context(), false, s.Pool); err == nil {
		t.Fatal("wrong marker")
	}
	target.Driver = "nas"
	target.Mount = target.Root
	target.Share = "host:/test"
	if _, err := target.Probe(t.Context(), false, s.Pool); err == nil {
		t.Fatal("silent local fallback")
	}
	for _, m := range []string{"nfs4 nas:/data", "cifs //nas/data"} {
		info := "1 0 0:1 / /srv/volume rw - " + m + " rw"
		if !matchesMount(info, "/srv/volume", strings.Fields(m)[1], "1") || matchesMount(info, "/srv/volume", "other", "1") || matchesMount(info, "/srv/volume", strings.Fields(m)[1], "2") {
			t.Fatal(info)
		}
	}
}

func TestOpenSSHTransfer(t *testing.T) {
	const server = "/usr/lib/openssh/sftp-server"
	if _, err := os.Stat(server); err != nil {
		t.Skip("no local SFTP subsystem")
	}
	s, src := setup(t)
	_, ssh, _, _, _ := sshFixture(t, func(ctx context.Context, kind, value string) *exec.Cmd {
		if kind != "subsystem" || value != "sftp" {
			return nil
		}
		return exec.CommandContext(ctx, server)
	})
	target := Target{Driver: "sftp", Root: t.TempDir(), ID: newID(), Host: ssh.Host, Port: ssh.Port, User: ssh.User, Identity: ssh.Identity, KnownHosts: ssh.KnownHosts}
	local := func(ctx context.Context) objects {
		o, err := target.open(ctx)
		must(t, err)
		return o
	}
	o := local(t.Context())
	must(t, o.put(marker, []byte(target.ID)))
	if err := o.put(marker, []byte("bad")); err == nil {
		t.Fatal("overwrote marker")
	}
	must(t, checkID(o, target.ID))
	v := save(t, s, src)
	_, entries, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	_, err = s.publishArchive(ctx, target, local(ctx), ProbeResult{}, v, entries, func(p CopyProgress) {
		if p.Phase == "目标读回校验" {
			cancel()
		}
	})
	cancel()
	if err == nil {
		t.Fatal("interrupted upload reported success")
	}
	if _, err = o.get(v.ID+".commit", 4096); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	_, err = s.publishArchive(t.Context(), target, o, ProbeResult{}, v, entries, nil)
	must(t, err)
	parts, err := filepath.Glob(filepath.Join(target.Root, "*.bin"))
	must(t, err)
	if len(parts) != 1 {
		t.Fatal("retry duplicated a completed part", parts)
	}
	_, err = s.publishArchive(t.Context(), target, o, ProbeResult{}, v, entries, nil)
	must(t, err)
}

func TestReconcileCopyIdentity(t *testing.T) {
	s, src := setup(t)
	v := save(t, s, src)
	target := archiveTarget(t, s)
	check := func(job, sum string, want, fail bool) {
		t.Helper()
		point := v.copyPoint()
		point.Digest = sum
		ok, e := target.ReconcileCopy(t.Context(), s.Config, job, point, nil)
		if ok != want || (e != nil) != fail {
			t.Fatal(ok, e)
		}
	}
	check(v.Job, v.Digest, false, false)
	_, e := s.Replicate(t.Context(), target, v.ID, nil)
	must(t, e)
	check(v.Job, v.Digest, true, false)
	check("other", v.Digest, false, true)
	check(v.Job, "wrong", false, true)
	index, e := filepath.Glob(filepath.Join(target.Root, "*.index"))
	must(t, e)
	if len(index) != 1 {
		t.Fatal(index)
	}
	must(t, os.Rename(index[0], index[0]+".missing"))
	check(v.Job, v.Digest, false, true)
	must(t, os.WriteFile(filepath.Join(target.Root, v.ID+".commit"), []byte("{}"), 0600))
	check(v.Job, v.Digest, false, true)
	must(t, os.Remove(filepath.Join(target.Root, marker)))
	check(v.Job, v.Digest, false, true)
}

func TestArchiveReservesIndexAndReceipt(t *testing.T) {
	s, src := setup(t)
	target := archiveTarget(t, s)
	v := save(t, s, src)
	_, entries, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	o, err := target.open(t.Context())
	must(t, err)
	defer o.close()
	// Enough for the payload alone. Neither the index nor the receipt should
	// be written. The verified part is available to the next attempt.
	free := uint64(v.Bytes)
	_, err = s.publishArchive(t.Context(), target, o, ProbeResult{Free: &free}, v, entries, nil)
	if err == nil || err.Error() != "目标可用空间不足" || free != 0 {
		t.Fatal("missing capacity failure", err, free)
	}
	for _, suffix := range []string{".commit", ".index"} {
		paths, err := filepath.Glob(filepath.Join(target.Root, "*"+suffix))
		must(t, err)
		if len(paths) != 0 {
			t.Fatal("unexpected metadata", paths)
		}
	}
	free = 1 << 20
	_, err = s.publishArchive(t.Context(), target, o, ProbeResult{Free: &free}, v, entries, nil)
	must(t, err)
	for _, suffix := range []string{".commit", ".index"} {
		paths, err := filepath.Glob(filepath.Join(target.Root, "*"+suffix))
		must(t, err)
		if len(paths) != 1 {
			t.Fatal(paths)
		}
		st, err := os.Stat(paths[0])
		must(t, err)
		free += uint64(st.Size())
	}
	if free != 1<<20 {
		t.Fatal("incorrect charge for metadata or reused part", free)
	}
}

type noSpaceObjects struct {
	objects
	err error
}

func (o noSpaceObjects) put(string, []byte) error { return o.err }

func TestArchiveProgressWithinOnePart(t *testing.T) {
	s, src := setup(t)
	for i := range 40 {
		must(t, os.WriteFile(filepath.Join(src, fmt.Sprint(i)), []byte("x"), 0600))
	}
	v := save(t, s, src)
	updates := map[string][]CopyProgress{}
	_, err := s.Replicate(t.Context(), archiveTarget(t, s), v.ID, func(p CopyProgress) {
		updates[p.Phase] = append(updates[p.Phase], p)
	})
	must(t, err)
	for _, phase := range []string{"传输", "目标读回校验"} {
		list := updates[phase]
		if len(list) == 0 || len(list) > 3 || list[len(list)-1].Entries != v.Entries || list[len(list)-1].Done != v.Bytes {
			t.Errorf("%s: expected part-level progress for %d entries, got %+v", phase, v.Entries, list)
		}
	}
}

func TestArchiveProgressBeforeSecondPartFailure(t *testing.T) {
	s, src := setup(t)
	must(t, os.Truncate(filepath.Join(src, "keep"), partSize))
	must(t, os.WriteFile(filepath.Join(src, "last"), []byte("x"), 0600))
	v := save(t, s, src)
	_, entries, err := s.Verify(t.Context(), v.ID)
	must(t, err)
	target := archiveTarget(t, s)
	o, err := target.open(t.Context())
	must(t, err)
	defer o.close()
	free := uint64(partSize)
	var last CopyProgress
	_, err = s.publishArchive(t.Context(), target, o, ProbeResult{Free: &free}, v, entries, func(p CopyProgress) { last = p })
	if err == nil || free != 0 || last.Phase != "传输" || last.Done != partSize || last.Entries != 1 || last.Count != 2 {
		t.Fatalf("unexpected transfer progress %+v, remaining %d, error %v", last, free, err)
	}
	if _, err := os.Stat(filepath.Join(target.Root, v.ID+".commit")); !os.IsNotExist(err) {
		t.Fatal("incomplete archive published", err)
	}
}

func TestArchivePartCapacityFailures(t *testing.T) {
	s, _ := setup(t)
	target := archiveTarget(t, s)
	o, err := target.open(t.Context())
	must(t, err)
	defer o.close()
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{syscall.EDQUOT, ErrQuota.Error()},
		{syscall.ENOSPC, "目标空间或 inode 不足"},
		{ErrSFTPUpload, ErrSFTPUpload.Error()},
		{ErrS3Transport, ErrS3Transport.Error()},
		{ErrS3Throttle, ErrS3Throttle.Error()},
		{ErrS3Denied, ErrS3Denied.Error()},
		{ErrS3Unavailable, ErrS3Unavailable.Error()},
		{ErrObjectLock, ErrObjectLock.Error()},
		{ErrSFTPPending, ErrSFTPPending.Error()},
	} {
		pathErr := &os.PathError{Op: "write", Path: "private", Err: tc.cause}
		writer := archiveWriter{
			ctx: t.Context(), r: receipt{Origin: newID()}, buf: []byte("test"),
			o: noSpaceObjects{objects: o, err: pathErr}, idx: &archiveIndex{Parts: make([]archivePart, 1)},
		}
		err := writer.flush()
		if !errors.Is(err, tc.cause) || len(writer.idx.Parts) != 1 || writer.written != 0 {
			t.Fatal(err, writer.idx.Parts)
		}
		if got := RemoteFailure(pathErr); got == nil || got.Error() != tc.want {
			t.Fatal(got)
		}
		want := tc.want
		if tc.cause != ErrSFTPPending {
			want = "分卷 2 写入失败，" + want
		}
		if got := RemoteFailure(err); got == nil || got.Error() != want {
			t.Fatal(got)
		}
	}
}
