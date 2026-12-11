package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scottfridwin/docker-smartclips/internal/config"
	"github.com/scottfridwin/docker-smartclips/internal/layout"
)

type fakeSink struct {
	mu    sync.Mutex
	clips map[string]*layout.Layout
	nfos  map[string][]byte
}

func newSink() *fakeSink {
	return &fakeSink{clips: map[string]*layout.Layout{}, nfos: map[string][]byte{}}
}

func (s *fakeSink) SetClip(path string, l *layout.Layout, nfo []byte, _ time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clips[path], s.nfos[path] = l, nfo
}

func (s *fakeSink) RemoveClip(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clips, path)
	delete(s.nfos, path)
}

func (s *fakeSink) get(path string) *layout.Layout {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clips[path]
}

func (s *fakeSink) waitFor(t *testing.T, path string, cond func(*layout.Layout) bool) *layout.Layout {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if l := s.get(path); cond(l) {
			return l
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
	return nil
}

type env struct {
	media, cache string
}

func setup(t *testing.T) env {
	t.Helper()
	e := env{media: t.TempDir(), cache: t.TempDir()}
	data, err := os.ReadFile("../../testdata/sample.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.media, "sample.mkv"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e env) engine(sink Sink) *Engine {
	return New(Options{MediaRoot: e.media, CacheDir: e.cache, Workers: 2}, sink, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func file(clips ...config.Clip) *config.File {
	return &config.File{Clips: clips, ModTime: time.Unix(1700000000, 0)}
}

var clipA = config.Clip{Input: "sample.mkv", Output: "A", Group: "G", Start: 5, End: 12,
	NfoType: "musicvideo", Metadata: map[string]any{"title": "A"}}

func TestBuildPublishAndReuseIndex(t *testing.T) {
	e := setup(t)
	sink := newSink()
	eng := e.engine(sink)
	eng.Apply(file(clipA))
	if sink.get("G/A") != nil {
		t.Fatal("published before being built")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	l := sink.waitFor(t, "G/A", func(l *layout.Layout) bool { return l != nil })
	if l.Kind != layout.KindMKV || l.ActualStart > 5 || l.ActualStart < 3.9 || l.Size == 0 {
		t.Errorf("layout %+v", l)
	}
	if string(sink.nfos["G/A"]) == "" {
		t.Error("no NFO")
	}

	// The status file is written for the UI.
	deadline := time.Now().Add(5 * time.Second)
	var status map[string]Status
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(eng.StatusPath()); err == nil && json.Unmarshal(b, &status) == nil && status["G/A"].State == StateReady {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status["G/A"].State != StateReady {
		t.Errorf("status %+v", status)
	}

	// A new engine publishes from the index immediately, without building.
	sink2 := newSink()
	eng2 := e.engine(sink2)
	eng2.Apply(file(clipA))
	if got := sink2.get("G/A"); got == nil || got.Built != l.Built {
		t.Errorf("not reused from the index: %+v", got)
	}
}

func TestSourceReplacedIsRebuilt(t *testing.T) {
	e := setup(t)
	sink := newSink()
	eng := e.engine(sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	eng.Apply(file(clipA))
	first := sink.waitFor(t, "G/A", func(l *layout.Layout) bool { return l != nil })

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(e.media, "sample.mkv"), later, later); err != nil {
		t.Fatal(err)
	}
	eng.Recheck()
	second := sink.waitFor(t, "G/A", func(l *layout.Layout) bool { return l != nil && l.Origin != first.Origin })
	if second.Origin.ModTime != later.UnixNano() {
		t.Errorf("rebuilt layout has origin %+v", second.Origin)
	}
}

func TestChangedRemovedAndInvalid(t *testing.T) {
	e := setup(t)
	sink := newSink()
	eng := e.engine(sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	b := config.Clip{Input: "sample.mkv", Output: "B", Start: 1, End: 3}
	eng.Apply(file(clipA, b))
	sink.waitFor(t, "B", func(l *layout.Layout) bool { return l != nil })

	changed := clipA
	changed.Start, changed.End = 20, 25
	evil := config.Clip{Input: "../../etc/passwd", Output: "Evil", Start: 1, End: 3}
	eng.Apply(file(changed, evil))
	sink.waitFor(t, "B", func(l *layout.Layout) bool { return l == nil })
	sink.waitFor(t, "G/A", func(l *layout.Layout) bool { return l != nil && l.Start == 20 })
	if sink.get("Evil") != nil {
		t.Error("invalid clip was published")
	}
	eng.mu.Lock()
	st := eng.clips["Evil"]
	eng.mu.Unlock()
	if st == nil || st.status.State != StateError {
		t.Errorf("invalid clip status %+v", st)
	}
}

func TestFollowsQualityUpgrade(t *testing.T) {
	e := setup(t)
	old := filepath.Join(e.media, "Movie (2020) - [Bluray-1080p].mkv")
	if err := os.Rename(filepath.Join(e.media, "sample.mkv"), old); err != nil {
		t.Fatal(err)
	}
	sink := newSink()
	eng := e.engine(sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	clip := config.Clip{Input: "Movie (2020) - [Bluray-1080p].mkv", Output: "U", Start: 2, End: 6}
	eng.Apply(file(clip))
	first := sink.waitFor(t, "U", func(l *layout.Layout) bool { return l != nil })

	// Radarr imports the upgrade under a new name and deletes the old file.
	upgraded := filepath.Join(e.media, "Movie (2020) - [Bluray-2160p].mkv")
	if err := os.Rename(old, upgraded); err != nil {
		t.Fatal(err)
	}
	eng.Recheck()
	second := sink.waitFor(t, "U", func(l *layout.Layout) bool { return l != nil && l != first })
	if second.Origin.Path != upgraded {
		t.Errorf("clip uses %s, want the upgraded file", second.Origin.Path)
	}
	eng.mu.Lock()
	st := eng.clips["U"].status
	eng.mu.Unlock()
	if st.Source != "Movie (2020) - [Bluray-2160p].mkv" || st.State != StateReady {
		t.Errorf("status %+v", st)
	}
}

func TestMultipartBuildAndCache(t *testing.T) {
	e := setup(t)
	sink := newSink()
	eng := e.engine(sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	c := config.Clip{Input: "sample.mkv", Output: "Parts", Start: 0, End: 5,
		Segments: []layout.TimeRange{{Start: 15, End: 20}}}
	eng.Apply(file(c))
	first := sink.waitFor(t, "Parts", func(l *layout.Layout) bool { return l != nil })
	if first.Kind != layout.KindMKV || len(first.ActualRanges) != 2 || first.ActualRanges[1].Start != 14 {
		t.Fatalf("multipart layout: %+v", first)
	}
	sink2 := newSink()
	e.engine(sink2).Apply(file(c))
	if got := sink2.get("Parts"); got == nil || got.Built != first.Built || len(got.ActualRanges) != 2 {
		t.Fatalf("multipart layout not reused: %+v", got)
	}
	c.Segments = []layout.TimeRange{{Start: 21, End: 25}}
	eng.Apply(file(c))
	next := sink.waitFor(t, "Parts", func(l *layout.Layout) bool {
		return l != nil && len(l.ActualRanges) == 2 && l.ActualRanges[1].Start == 20
	})
	if next.Built == first.Built {
		t.Fatal("changing a part reused the old layout")
	}
}

func TestRemuxMultipart(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	e := setup(t)
	mp4 := filepath.Join(e.media, "sample.mp4")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-i", filepath.Join(e.media, "sample.mkv"),
		"-map", "0:v", "-map", "0:a", "-c", "copy", "-tag:v", "hvc1", mp4).CombinedOutput(); err != nil {
		t.Fatalf("making mp4: %v %s", err, out)
	}
	eng := e.engine(newSink())
	if err := os.MkdirAll(filepath.Join(e.cache, "index"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.cache, "remux"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := config.Clip{Input: "sample.mp4", Output: "Parts", Start: 0, End: 5,
		Segments: []layout.TimeRange{{Start: 14, End: 20}}}
	origin, err := layout.Stat(mp4)
	if err != nil {
		t.Fatal(err)
	}
	l, err := eng.build(context.Background(), c, mp4, clipKey(c, origin))
	if err != nil {
		t.Fatal(err)
	}
	if l.Kind != layout.KindRemux {
		t.Fatalf("kind %s", l.Kind)
	}
	if out, err := exec.Command(ffmpeg, "-v", "error", "-xerror", "-i", l.Data.Path, "-map", "0:v", "-map", "0:a", "-f", "null", "-").CombinedOutput(); err != nil {
		t.Fatalf("decode: %v %s", err, out)
	}
	hashes := func(path string, at string, frames string) []byte {
		t.Helper()
		out, err := exec.Command(ffmpeg, "-v", "error", "-ss", at, "-i", path, "-map", "0:v", "-frames:v", frames, "-fps_mode", "passthrough", "-f", "framemd5", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		var sums [][]byte
		for _, line := range bytes.Split(out, []byte("\n")) {
			if f := bytes.Split(line, []byte(",")); len(line) > 0 && line[0] != '#' && len(f) == 6 {
				sums = append(sums, bytes.TrimSpace(f[5]))
			}
		}
		return bytes.Join(sums, nil)
	}
	all := hashes(l.Data.Path, "0", "1000")
	source := hashes(mp4, "0", "1000")
	if len(source) < 360*32 {
		t.Fatal("source has too few frames")
	}
	first := source[12*32 : 24*32]
	second := source[348*32 : 360*32]
	if a, b := bytes.Index(all, first), bytes.Index(all, second); len(first) == 0 || len(second) == 0 || a < 0 || b <= a {
		t.Errorf("remuxed video does not contain both source parts in order")
	}
	if bytes.Contains(all, source[192*32:204*32]) {
		t.Error("remuxed video contains frames from the excluded middle")
	}
	var duration float64
	for _, r := range l.ActualRanges {
		duration += r.End - r.Start
	}
	// B-frame decode order can drop a few frames at each end.
	if frames := float64(len(all) / 32); math.Abs(frames-duration*24) > 8 {
		t.Errorf("decoded %.0f frames, expected about %.0f", frames, duration*24)
	}
	c.Segments[0] = layout.TimeRange{Start: 99, End: 100}
	if _, err := eng.build(context.Background(), c, mp4, clipKey(c, origin)); err == nil || !strings.Contains(err.Error(), "part 2") {
		t.Errorf("empty part should fail: %v", err)
	}
}

func TestRemuxNonMatroska(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	e := setup(t)
	mp4 := filepath.Join(e.media, "sample.mp4")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-i", filepath.Join(e.media, "sample.mkv"),
		"-map", "0:v", "-map", "0:a", "-c", "copy", "-tag:v", "hvc1", mp4).CombinedOutput(); err != nil {
		t.Fatalf("making mp4: %v %s", err, out)
	}
	sink := newSink()
	eng := e.engine(sink)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	eng.Start(ctx)
	eng.Apply(file(config.Clip{Input: "sample.mp4", Output: "M", Start: 3, End: 9}))
	l := sink.waitFor(t, "M", func(l *layout.Layout) bool { return l != nil })
	if l.Kind != layout.KindRemux || filepath.Dir(l.Data.Path) != filepath.Join(e.cache, "remux") {
		t.Errorf("layout %+v", l)
	}
	if out, err := exec.Command(ffmpeg, "-v", "error", "-xerror", "-i", l.Data.Path, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Errorf("remuxed clip doesn't decode: %v %s", err, out)
	}
}
