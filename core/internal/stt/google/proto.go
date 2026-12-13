package google

import (
	"encoding/binary"
	"math"
)

// This file decodes the protobuf SpeechRecognitionEvent messages the
// full-duplex downstream emits. Only the fields the reference parser uses are
// decoded; everything else is skipped by wire type.

// maxStreamResults mirrors the reference's fixed result array size.
const maxStreamResults = 8

// maxStreamFrame caps a downstream protobuf frame; real frames are tiny.
const maxStreamFrame = 1 << 20

type speechEvent struct {
	status     int
	endpointer int
	results    []speechResult
}

type speechResult struct {
	transcript string
	isFinal    bool
	stability  float32
	confidence float32
}

// decodeSpeechEvent parses one SpeechRecognitionEvent. ok is false when the
// message uses an unknown wire type (the caller then treats the frame as
// malformed and keeps reading).
func decodeSpeechEvent(data []byte) (speechEvent, bool) {
	var out speechEvent
	out.endpointer = -1
	i := 0
	for i < len(data) {
		tag, next, ok := readVarint(data, i)
		if !ok {
			break
		}
		i = next
		field, wire := uint32(tag>>3), uint32(tag&7)
		if field == 0 {
			break
		}
		switch wire {
		case 0:
			v, next, ok := readVarint(data, i)
			if !ok {
				i = len(data)
				break
			}
			i = next
			switch field {
			case 1:
				out.status = int(v)
			case 4:
				out.endpointer = int(v)
			}
		case 1:
			i = clampAdd(i, 8, len(data))
		case 2:
			ln, next, ok := readVarint(data, i)
			if !ok {
				i = len(data)
				break
			}
			i = next
			if ln > uint64(len(data)-i) {
				i = len(data)
				break
			}
			if field == 2 && len(out.results) < maxStreamResults {
				out.results = append(out.results, decodeResult(data[i:i+int(ln)]))
			}
			i += int(ln)
		case 5:
			i = clampAdd(i, 4, len(data))
		default:
			return out, false
		}
	}
	return out, true
}

func decodeResult(data []byte) speechResult {
	var res speechResult
	i := 0
	for i < len(data) {
		tag, next, ok := readVarint(data, i)
		if !ok {
			break
		}
		i = next
		field, wire := uint32(tag>>3), uint32(tag&7)
		switch wire {
		case 0:
			v, next, ok := readVarint(data, i)
			if !ok {
				return res
			}
			i = next
			if field == 2 {
				res.isFinal = v != 0
			}
		case 2:
			ln, next, ok := readVarint(data, i)
			if !ok {
				return res
			}
			i = next
			if ln > uint64(len(data)-i) {
				return res
			}
			res = decodeAlternative(data[i:i+int(ln)], res)
			i += int(ln)
		case 5:
			if i+4 > len(data) {
				return res
			}
			f := math.Float32frombits(binary.LittleEndian.Uint32(data[i:]))
			i += 4
			if field == 3 {
				res.stability = f
			}
		default:
			return res
		}
	}
	return res
}

func decodeAlternative(data []byte, res speechResult) speechResult {
	i := 0
	for i < len(data) {
		tag, next, ok := readVarint(data, i)
		if !ok {
			return res
		}
		i = next
		field, wire := uint32(tag>>3), uint32(tag&7)
		switch wire {
		case 0:
			_, next, ok := readVarint(data, i)
			if !ok {
				return res
			}
			i = next
		case 2:
			ln, next, ok := readVarint(data, i)
			if !ok {
				return res
			}
			i = next
			if ln > uint64(len(data)-i) {
				return res
			}
			if field == 1 {
				res.transcript = string(data[i : i+int(ln)])
			}
			i += int(ln)
		case 5:
			if i+4 > len(data) {
				return res
			}
			f := math.Float32frombits(binary.LittleEndian.Uint32(data[i:]))
			i += 4
			if field == 2 {
				res.confidence = f
			}
		default:
			return res
		}
	}
	return res
}

// readVarint reads a base-128 varint at pos, returning the value and the
// position after it. ok is false on truncated or overlong input.
func readVarint(data []byte, pos int) (uint64, int, bool) {
	var v uint64
	shift := 0
	for pos < len(data) && shift < 64 {
		b := data[pos]
		pos++
		v |= uint64(b&0x7F) << shift
		shift += 7
		if b&0x80 == 0 {
			return v, pos, true
		}
	}
	return 0, pos, false
}

func clampAdd(pos, add, limit int) int {
	pos += add
	if pos > limit {
		return limit
	}
	return pos
}
