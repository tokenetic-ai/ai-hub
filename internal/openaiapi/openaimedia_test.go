package openaiapi

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestMP3DurationSkipsID3(t *testing.T) {
	frame := append([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 15996)...) // 128 kbps: one second
	// An ID3 tag with a 2-byte body (10 | 2 is 10, so the size must be added,
	// not or-ed) holding a frame sync; with the two bytes after it, a scan
	// starting inside the tag reads a 32 kbps frame.
	tag := []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 2, 0xFF, 0xFB, 0x10, 0x00}
	if d := mp3Duration(append(tag, frame...)); math.Abs(d-1) > 0.001 {
		t.Errorf("duration %v, want 1", d)
	}
}

func TestWavToPCM(t *testing.T) {
	if pcm, err := wavToPCM(fakes.TestWAV(24000, 1000, 10), 24000); err != nil || len(pcm) != 20 || int16(binary.LittleEndian.Uint16(pcm)) != 1000 {
		t.Errorf("same rate: %v %v", pcm, err)
	}
	if pcm, err := wavToPCM(fakes.TestWAV(48000, -2000, 100), 24000); err != nil || len(pcm) != 100 || int16(binary.LittleEndian.Uint16(pcm[10:])) != -2000 {
		t.Errorf("48 kHz: %d %v", len(pcm), err)
	}
	// 32-bit float, stereo, 12 kHz.
	var b bytes.Buffer
	le := binary.LittleEndian
	data := new(bytes.Buffer)
	for i := 0; i < 6; i++ {
		binary.Write(data, le, math.Float32bits(0.5))
		binary.Write(data, le, math.Float32bits(0))
	}
	b.WriteString("RIFF")
	binary.Write(&b, le, uint32(36+data.Len()))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(3), uint16(2), uint32(12000), uint32(12000 * 8), uint16(8), uint16(32)} {
		binary.Write(&b, le, v)
	}
	b.WriteString("data")
	binary.Write(&b, le, uint32(data.Len()))
	b.Write(data.Bytes())
	pcm, err := wavToPCM(b.Bytes(), 24000)
	if err != nil || len(pcm) != 24 || int16(le.Uint16(pcm)) != 8192 {
		t.Errorf("float stereo: %d %v %v", len(pcm), pcm[:4], err)
	}
	if _, err := wavToPCM([]byte("nope"), 24000); err == nil {
		t.Error("not a WAV")
	}
}

func TestSniffAudio(t *testing.T) {
	for want, b := range map[string][]byte{
		"wav": fakes.TestWAV(8000, 0, 1), "mp3": []byte("ID3\x04\x00\x00"), "flac": []byte("fLaC...."), "ogg": []byte("OggS...."),
		"webm": {0x1A, 0x45, 0xDF, 0xA3, 0}, "mp4": []byte("\x00\x00\x00\x20ftypM4A "), "aac": {0xFF, 0xF1, 0x50, 0x80},
	} {
		if got := sniffAudio(b); got != want {
			t.Errorf("%s: got %q", want, got)
		}
	}
	if sniffAudio([]byte("hello")) != "" {
		t.Error("text is not audio")
	}
}
