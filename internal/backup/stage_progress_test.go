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
