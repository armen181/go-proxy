// Package flacenc implements a minimal FLAC encoder for 16 kHz mono 16-bit
// PCM — a Go port of the esp32s3-voice-assistant reference
// (components/flac/src/flac_encoder.c). Frames use verbatim (uncompressed)
// subframes, which is all the Google dictation STT endpoint needs; this
// keeps the encoder tiny and dependency-free (no CGO, no codec library).
package flacenc

const (
	BlockSize  = 4096
	SampleRate = 16000
)

// Encode returns a complete FLAC stream for samples with a STREAMINFO block
// that records the exact sample count (the batch path uses this).
func Encode(samples []int16) []byte {
	out := emitStreamInfo(nil, uint64(len(samples)))
	for offset, frame := 0, uint64(0); offset < len(samples); frame++ {
		n := len(samples) - offset
		if n > BlockSize {
			n = BlockSize
		}
		out = emitFrame(out, samples[offset:offset+n], frame)
		offset += n
	}
	return out
}

// Stream incrementally encodes a session whose total sample count is not
// known up front (STREAMINFO then carries 0 samples, like the reference
// streaming encoder). Write may be called any number of times; Finish
// flushes the final partial block.
type Stream struct {
	out        []byte
	pending    []int16
	frameIndex uint64
	finished   bool
}

func (s *Stream) Write(samples []int16) {
	if s.finished || len(samples) == 0 {
		return
	}
	if s.out == nil {
		s.out = emitStreamInfo(nil, 0)
	}
	for len(samples) > 0 {
		room := BlockSize - len(s.pending)
		take := len(samples)
		if take > room {
			take = room
		}
		s.pending = append(s.pending, samples[:take]...)
		samples = samples[take:]
		if len(s.pending) == BlockSize {
			s.out = emitFrame(s.out, s.pending, s.frameIndex)
			s.frameIndex++
			s.pending = s.pending[:0]
		}
	}
}

func (s *Stream) Finish() {
	if s.finished {
		return
	}
	s.finished = true
	if s.out == nil {
		return
	}
	if len(s.pending) > 0 {
		s.out = emitFrame(s.out, s.pending, s.frameIndex)
		s.frameIndex++
		s.pending = s.pending[:0]
	}
}

// Bytes returns the FLAC bytes produced so far (valid after Finish).
func (s *Stream) Bytes() []byte { return s.out }

// emitStreamInfo appends the "fLaC" marker and a STREAMINFO metadata block.
func emitStreamInfo(out []byte, totalSamples uint64) []byte {
	out = append(out, 'f', 'L', 'a', 'C')
	out = append(out, 0x80, 0x00, 0x00, 34) // last block, type 0, length 34

	remainder := uint16(totalSamples % BlockSize)
	minBlock := uint16(BlockSize)
	if remainder != 0 {
		minBlock = remainder
	}
	out = appendU16(out, minBlock)
	out = appendU16(out, BlockSize)
	out = appendU24(out, 0) // min frame size (unknown)
	out = appendU24(out, 0) // max frame size (unknown)

	const (
		sr   = SampleRate
		ch   = 0  // channels-1
		bps1 = 15 // bits-per-sample-1
	)
	out = append(out,
		byte((sr>>12)&0xFF),
		byte((sr>>4)&0xFF),
		byte(((sr&0xF)<<4)|(ch<<1)|(bps1>>4)),
		byte(((bps1&0xF)<<4)|byte((totalSamples>>32)&0x0F)),
		byte(totalSamples>>24),
		byte(totalSamples>>16),
		byte(totalSamples>>8),
		byte(totalSamples),
	)
	return append(out, make([]byte, 16)...) // MD5 unset
}

// emitFrame appends one fixed-blocking FLAC frame holding n verbatim samples.
func emitFrame(out []byte, samples []int16, frameIndex uint64) []byte {
	start := len(out)
	out = append(out, 0xFF, 0xF8)
	if len(samples) == BlockSize {
		out = append(out, 0xC5)
	} else {
		out = append(out, 0x75)
	}
	out = append(out, 0x08) // mono | 16-bit | reserved 0
	out = appendUTF8(out, frameIndex)
	if len(samples) != BlockSize {
		out = appendU16(out, uint16(len(samples)-1))
	}
	out = append(out, crc8(out[start:]))

	out = append(out, 0x02) // verbatim subframe
	for _, v := range samples {
		out = append(out, byte(uint16(v)>>8), byte(v))
	}
	return appendU16(out, crc16(out[start:]))
}

func appendU16(out []byte, v uint16) []byte {
	return append(out, byte(v>>8), byte(v))
}

func appendU24(out []byte, v uint32) []byte {
	return append(out, byte(v>>16), byte(v>>8), byte(v))
}

// appendUTF8 encodes a frame sample number per the FLAC spec (1..6 bytes).
func appendUTF8(out []byte, v uint64) []byte {
	switch {
	case v < 0x80:
		return append(out, byte(v))
	case v < 0x800:
		return append(out, byte(0xC0|(v>>6)), byte(0x80|(v&0x3F)))
	case v < 0x10000:
		return append(out, byte(0xE0|(v>>12)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	case v < 0x200000:
		return append(out, byte(0xF0|(v>>18)), byte(0x80|((v>>12)&0x3F)),
			byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	default:
		return append(out, byte(0xF8|(v>>24)), byte(0x80|((v>>18)&0x3F)),
			byte(0x80|((v>>12)&0x3F)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	}
}

func crc8(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc ^= b
		for i := 0; i < 8; i++ {
			if crc&0x80 != 0 {
				crc = crc<<1 ^ 0x07
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func crc16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
