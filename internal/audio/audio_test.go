package audio

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func tone(t *testing.T, name, dur string) string {
	t.Helper()
	if err := CheckTools(); err != nil {
		t.Skip(err)
	}
	p := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration="+dur, p).CombinedOutput(); err != nil {
		t.Fatalf("generate audio: %v: %s", err, out)
	}
	return p
}

func TestSplit(t *testing.T) {
	// m4a can't be cut by byte ranges, so it is the interesting container.
	for _, name := range []string{"a.mp3", "a.m4a", "a.ogg", "a.wav"} {
		t.Run(name, func(t *testing.T) {
			src := tone(t, name, "150")
			d, err := Duration(context.Background(), src)
			if err != nil || math.Abs(d-150) > 1 {
				t.Fatalf("Duration = %v, %v", d, err)
			}
			chunks, err := Split(context.Background(), src, t.TempDir(), 60)
			if err != nil {
				t.Fatal(err)
			}
			if len(chunks) != 3 {
				t.Fatalf("got %d chunks, want 3: %+v", len(chunks), chunks)
			}
			total := 0.0
			for i, c := range chunks {
				if math.Abs(c.StartSec-float64(i*59)) > 0.5 {
					t.Errorf("chunk %d starts at %v", i, c.StartSec)
				}
				real, err := Duration(context.Background(), c.Path)
				if err != nil || math.Abs(real-c.DurationSec) > 0.5 {
					t.Errorf("chunk %d: listed %v, probed %v (%v)", i, c.DurationSec, real, err)
				}
				if c.DurationSec > 60 || real > 60 {
					t.Errorf("chunk %d runs over the minute: %v / %v", i, c.DurationSec, real)
				}
				total += c.DurationSec
			}
			if math.Abs(total-150) > 1 {
				t.Errorf("chunks add up to %v s", total)
			}
		})
	}
}

// A playlist served as "audio" must not make ffmpeg open what it points at.
// Both names below are ones ffmpeg's own defaults would accept.
func TestSplit_RejectsPlaylists(t *testing.T) {
	secret := tone(t, "secret.mp3", "5")
	for name, body := range map[string]string{
		"episode.m3u8": "#EXTM3U\n#EXT-X-TARGETDURATION:5\n#EXTINF:5,\nsecret.mp3\n#EXT-X-ENDLIST\n",
		"episode":      "ffconcat version 1.0\nfile 'secret.mp3'\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(filepath.Dir(secret), name)
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Split(context.Background(), p, t.TempDir(), 60); !errors.Is(err, ErrUnreadable) {
				t.Errorf("Split err = %v, want ErrUnreadable", err)
			}
		})
	}
}
