// Package audio measures and splits episode audio with ffmpeg.
package audio

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// inputArgs restrict what ffmpeg may do with a downloaded file. The file is
// untrusted: without the whitelists, a playlist posing as audio could make
// ffmpeg read local files or contact other hosts.
var inputArgs = []string{
	"-protocol_whitelist", "file",
	"-format_whitelist", "mp3,mov,aac,ogg,wav,flac,matroska,webm",
}

// Chunk is one piece of an episode, ready to send.
type Chunk struct {
	Path        string
	StartSec    float64
	DurationSec float64
}

// ErrUnreadable means the file isn't audio ffmpeg can decode; retrying
// won't help.
var ErrUnreadable = errors.New("音声として読めません")

// Duration asks ffprobe for the length in seconds.
func Duration(ctx context.Context, path string) (float64, error) {
	args := append([]string{"-v", "error"}, inputArgs...)
	args = append(args, "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", "file:"+path)
	out, err := run(ctx, "ffprobe", args...)
	if err != nil {
		return 0, err
	}
	d, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%w: 長さがわかりません", ErrUnreadable)
	}
	return d, nil
}

// Split decodes src into mono MP3 chunks of just under chunkSec seconds in
// destDir. The API bills by the started minute, and cutting at exactly 25:00
// yields 25:00.05 of audio, i.e. 26 minutes; hence the second less. 48 kbps keeps 29 minutes near 10 MB, well under the API's 30 MB,
// and is plenty for speech at Whisper's native 16 kHz.
func Split(ctx context.Context, src, destDir string, chunkSec int) ([]Chunk, error) {
	list := filepath.Join(destDir, "chunks.csv")
	args := append([]string{"-nostdin", "-v", "error"}, inputArgs...)
	args = append(args, "-i", "file:"+src,
		"-map", "0:a:0", "-vn", "-sn", "-dn", "-map_metadata", "-1",
		"-ac", "1", "-ar", "16000", "-c:a", "libmp3lame", "-b:a", "48k",
		"-f", "segment", "-segment_time", strconv.Itoa(max(1, chunkSec-1)), "-reset_timestamps", "1",
		"-segment_list", list, "-segment_list_type", "csv",
		filepath.Join(destDir, "chunk%04d.mp3"))
	if _, err := run(ctx, "ffmpeg", args...); err != nil {
		return nil, err
	}

	b, err := os.ReadFile(list)
	if err != nil {
		return nil, fmt.Errorf("audio: read segment list: %w", err)
	}
	rows, err := csv.NewReader(bytes.NewReader(b)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("audio: parse segment list: %w", err)
	}
	var chunks []Chunk
	for _, r := range rows {
		if len(r) != 3 {
			return nil, fmt.Errorf("audio: unexpected segment list row %q", r)
		}
		start, err1 := strconv.ParseFloat(r[1], 64)
		end, err2 := strconv.ParseFloat(r[2], 64)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("audio: parse segment list: %w", err)
		}
		// The encoder can leave a sliver behind the last full chunk.
		if end-start < 0.5 && len(chunks) > 0 {
			continue
		}
		chunks = append(chunks, Chunk{Path: filepath.Join(destDir, r[0]), StartSec: start, DurationSec: end - start})
	}
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: 音声が空です", ErrUnreadable)
	}
	return chunks, nil
}

// CheckTools reports whether ffmpeg and ffprobe are installed.
func CheckTools() error {
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("%s が見つかりません: %w", name, err)
		}
	}
	return nil
}

func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndexByte(msg, '\n'); i >= 0 {
			msg = msg[i+1:]
		}
		// ffmpeg quotes the local path; it means nothing to the reader.
		if i := strings.LastIndex(msg, ": "); i >= 0 {
			msg = msg[i+2:]
		}
		return "", fmt.Errorf("%w: %s", ErrUnreadable, msg)
	}
	if err != nil {
		return "", fmt.Errorf("audio: run %s: %w", name, err)
	}
	return stdout.String(), nil
}
