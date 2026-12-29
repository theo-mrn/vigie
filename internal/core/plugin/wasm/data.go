package wasm

import (
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero/api"
)

// More sections of a module.
const (
	sectionStart     = 8
	sectionData      = 11
	sectionDataCount = 12
)

// segment is data to copy in the memory of a module before it starts.
type segment struct {
	offset uint32
	data   []byte
}

// withoutData returns the module without its data section, and the data to
// copy in its memory before it runs (see [writeData]).
//
// wazero keeps the data of a module for as long as it runs, besides the copy
// in its memory: about 1 MB per MB of module built with Go. Copied by Vigie,
// the data is freed once in memory.
//
// It only takes data it can copy the same way: active segments of the memory
// at constant offsets, in a module without a start function (it would run
// before the copy) and without instructions on segments (a data count
// section announces them).
func withoutData(module []byte) ([]byte, []segment, error) {
	const header = 8
	if len(module) < header {
		return nil, nil, errTruncated
	}
	out := make([]byte, header, len(module))
	copy(out, module)
	var segs []segment
	for r := (&reader{b: module[header:]}); r.more(); {
		start := r.at
		id := r.byte()
		content := r.bytes(r.u32())
		if r.err != nil {
			return nil, nil, r.err
		}
		switch id {
		case sectionStart:
			return nil, nil, errors.New("start function")
		case sectionDataCount:
			return nil, nil, errors.New("instructions on data segments")
		case sectionData:
			var err error
			if segs, err = segments(content); err != nil {
				return nil, nil, fmt.Errorf("data section: %w", err)
			}
			continue
		}
		out = append(out, module[header+start:header+r.at]...)
	}
	if segs == nil {
		return nil, nil, errors.New("no data")
	}
	return out, segs, nil
}

func segments(content []byte) ([]segment, error) {
	c := &reader{b: content}
	n := c.u32()
	segs := make([]segment, 0, n)
	for range n {
		switch c.u32() {
		case 0: // active, memory 0
		case 2: // active, explicit memory
			if c.u32() != 0 {
				return nil, errors.New("memory other than 0")
			}
		default:
			return nil, errors.New("passive segment")
		}
		if c.byte() != 0x41 { // i32.const
			return nil, errors.New("offset not constant")
		}
		offset, ok := c.s32()
		if !ok || offset < 0 || c.byte() != 0x0b { // end
			return nil, errors.New("offset not constant")
		}
		segs = append(segs, segment{offset: uint32(offset), data: c.bytes(c.u32())})
	}
	if c.err != nil || c.more() {
		return nil, errors.Join(errTruncated, c.err)
	}
	return segs, nil
}

// s32 reads a signed LEB128 number of 32 bits.
func (r *reader) s32() (int32, bool) {
	var v int64
	for shift := 0; shift < 35; shift += 7 {
		b := r.byte()
		v |= int64(b&0x7f) << shift
		if b < 0x80 {
			if shift < 32 && b&0x40 != 0 {
				v |= -1 << (shift + 7)
			}
			return int32(v), r.err == nil && v >= -1<<31 && v < 1<<31 //nolint:gosec // checked
		}
	}
	return 0, false
}

// writeData copies the data taken by [withoutData] in the memory of a
// module, as instantiating it would have.
func writeData(mem api.Memory, segs []segment) error {
	if mem == nil {
		return errors.New("module without memory")
	}
	for i, s := range segs {
		if !mem.Write(s.offset, s.data) {
			return fmt.Errorf("data segment %d: out of bounds memory access", i)
		}
	}
	return nil
}
