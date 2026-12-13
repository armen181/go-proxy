// Package testsupport holds small helpers shared by the STT live tests:
// decoding the 16 kHz mono PCM fixtures used as stand-in microphone input.
package testsupport

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
)

// ReadRaw reads a headerless s16le 16 kHz mono file.
func ReadRaw(path string) ([]int16, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return pcmFromBytes(raw), nil
}

// ReadWAV reads a PCM s16le 16 kHz mono WAV file, rejecting anything else.
func ReadWAV(path string) ([]int16, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) < 12 || string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" {
		return nil, fmt.Errorf("%s: not a RIFF/WAVE file", path)
	}
	for off := 12; off+8 <= len(raw); {
		id := string(raw[off : off+4])
		size := int(binary.LittleEndian.Uint32(raw[off+4:]))
		body := raw[off+8:]
		if size > len(body) {
			return nil, fmt.Errorf("%s: truncated %s chunk", path, strings.TrimSpace(id))
		}
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, fmt.Errorf("%s: short fmt chunk", path)
			}
			format := binary.LittleEndian.Uint16(body[0:])
			channels := binary.LittleEndian.Uint16(body[2:])
			rate := binary.LittleEndian.Uint32(body[4:])
			bits := binary.LittleEndian.Uint16(body[14:])
			if format != 1 || channels != 1 || rate != 16000 || bits != 16 {
				return nil, fmt.Errorf("%s: want PCM 16 kHz mono 16-bit, got format=%d ch=%d rate=%d bits=%d",
					path, format, channels, rate, bits)
			}
		case "data":
			return pcmFromBytes(body[:size]), nil
		}
		off += 8 + size + (size & 1)
	}
	return nil, fmt.Errorf("%s: no data chunk", path)
}

func pcmFromBytes(b []byte) []int16 {
	pcm := make([]int16, len(b)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return pcm
}
