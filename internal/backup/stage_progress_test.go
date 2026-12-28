package backup

import (
	"strings"
	"testing"
	"time"
)

func TestStageProgress(t *testing.T) {
	var m StageProgress
	start := time.Unix(1000, 0)
	update := func(phase string, done, total int64, ms int) string {
		return m.Update(CopyProgress{Phase: phase, Done: done, Total: total}, start.Add(time.Duration(ms)*time.Millisecond))
	}
	if s := update("传输", 0, 4096, 0); s != "传输 0% · 0/4096 B" {
		t.Fatal(s)
	}
	if s := update("传输", 512, 4096, 400); s != "" {
		t.Fatal(s)
	}
	if s := update("传输", 2048, 4096, 2000); !strings.Contains(s, "50%") || !strings.Contains(s, "1.0 KiB/s · 本阶段预计剩余 2s") {
		t.Fatal(s)
	}
	if s := update("传输", 4096, 4096, 2100); !strings.Contains(s, "100%") || strings.Contains(s, "剩余") {
		t.Fatal(s)
	}
	if s := update("传输", 4096, 4096, 2110); s != "" {
		t.Fatal(s)
	}
	if s := update("目标读回校验", 0, 4096, 2120); strings.Contains(s, "/s") || !strings.Contains(s, "0%") {
		t.Fatal(s)
	}
	if s := update("目标读回校验", 1024, 4096, 4120); !strings.Contains(s, "512 B/s · 本阶段预计剩余 6s") {
		t.Fatal(s)
	}
	if s := update("传输", 200, 0, 5000); strings.Contains(s, "%") || !strings.Contains(s, "已处理") {
		t.Fatal(s)
	}
	if s := update("传输", 4097, 4096, 7000); strings.Contains(s, "%") || strings.Contains(s, "剩余") {
		t.Fatal(s)
	}
}

func TestProgressEntryBoundary(t *testing.T) {
	var m StageProgress
	start := time.Now()
	p := CopyProgress{Phase: "主池读回校验", Total: 16, Done: 16, Count: 1}
	if s := m.Update(p, start); strings.Contains(s, "100%") {
		t.Fatal(s)
	}
	p.Entries = 1
	if s := m.Update(p, start); !strings.Contains(s, "100%") || !strings.Contains(s, "1/1 项") {
		t.Fatal(s)
	}
}

func TestRsyncProgressFragments(t *testing.T) {
	var lines []string
	w := progressWriter{total: 2048, emit: func(line string) { lines = append(lines, line) }}
	for i, chunk := range []string{"remote banner\n  102", "4B  1%  777B/s 0:00:01 secret", "\r 2048B  2%  more secret\r\n", " 999999999999999999999B 22% secret\n"} {
		_, err := w.Write([]byte(chunk))
		must(t, err)
		if i == 1 && len(lines) != 1 {
			t.Fatal("progress waiting for next line")
		}
	}
	if len(lines) != 2 || lines[0] != "传输 50% · 1024/2048 B" || lines[1] != "传输 100% · 2048/2048 B" {
		t.Fatal(lines)
	}
}

func TestStageProgressSmallFirstFile(t *testing.T) {
	var meter StageProgress
	start := time.Unix(1000, 0)
	line := func(phase string, done, total int64, seconds int) string {
		return meter.Update(CopyProgress{Phase: phase, Done: done, Total: total}, start.Add(time.Duration(seconds)*time.Second))
	}
	const total = (128 << 10) + 5
	line("传输", 0, total, 0)
	// rsync can report a tiny marker while its first large block is in flight.
	if got := line("传输", 5, total, 2); !strings.Contains(got, "5/131077 B") || strings.Contains(got, "剩余") {
		t.Fatalf("extrapolated from a five-byte file: %s", got)
	}
	if got := line("传输", 10, total, 3); strings.Contains(got, "剩余") {
		t.Fatalf("extrapolated from two tiny files: %s", got)
	}
	if got := line("传输", 32773, total, 4); !strings.Contains(got, "8.0 KiB/s · 本阶段预计剩余 6s") {
		t.Fatal(got)
	}
	if got := line("传输", 65541, total, 6); !strings.Contains(got, "本阶段预计剩余 4s") {
		t.Fatal(got)
	}
	if got := line("传输", total, total, 8); !strings.Contains(got, "100%") || strings.Contains(got, "剩余") {
		t.Fatal(got)
	}
	line("读回", 0, total, 9)
	if got := line("读回", 65538, total, 11); !strings.Contains(got, "本阶段预计剩余 3s") {
		t.Fatalf("previous phase skewed estimate: %s", got)
	}
}

func TestStageProgressSparseSamples(t *testing.T) {
	var meter StageProgress
	start := time.Unix(100, 0)
	const total = 46<<20 + 5
	for _, tc := range []struct {
		seconds, done int
		want          string
	}{
		{0, 0, ""},
		{32, 32773, ""},
		{48, 65541, "6h32m"},
		{64, 65541, ""},
		{80, 98309, "9h47m36s"},
		{81, 5, ""},
		{83, 10, ""},
		{97, 32773, "6h32m16s"},
	} {
		s := meter.Update(CopyProgress{Phase: "传输", Done: int64(tc.done), Total: total}, start.Add(time.Duration(tc.seconds)*time.Second))
		if tc.want == "" && strings.Contains(s, "剩余") || tc.want != "" && !strings.Contains(s, tc.want) {
			t.Errorf("%+v: %s", tc, s)
		}
	}
}
