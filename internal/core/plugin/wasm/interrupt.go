package wasm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// stopGlobal is the exported variable added to modules: they trap soon after
// it is set.
const stopGlobal = "vigie.stop"

// checkEvery is how many iterations of loops, and calls, a module runs
// between two checks: long enough for their cost to vanish, short enough to
// be a fraction of a millisecond.
const checkEvery = 1000

// Sections of a module that matter here.
const (
	sectionCustom = 0
	sectionImport = 2
	sectionMemory = 5
	sectionGlobal = 6
	sectionExport = 7
	sectionCode   = 10
)

var errTruncated = errors.New("truncated")

// interruptible returns the module with checks added to its loops, and to the
// functions that call others: once in [checkEvery] times, the module goes
// through Go code, then traps if the exported variable [stopGlobal] is set.
//
// Going through Go code matters as much as stopping: the Go runtime cannot
// suspend compiled WebAssembly, so that a collection of the garbage of Vigie
// would wait, and all of Vigie with it, for the end of a long computation.
//
// wazero can do it too (WithCloseOnContextDone), but at every iteration,
// which makes modules about five times slower.
//
// It knows the instructions of WebAssembly 2.0, which are the ones wazero
// accepts by default, and fails on others.
func interruptible(module []byte) ([]byte, error) {
	const header = 8
	if len(module) < header {
		return nil, errTruncated
	}
	out := make([]byte, header, len(module)+len(module)/8)
	copy(out, module)
	var stop uint32 // the index of the variable: after the existing ones
	var memory, added, exported bool
	section := func(id byte, content []byte) {
		out = append(out, id)
		out = binary.AppendUvarint(out, uint64(len(content)))
		out = append(out, content...)
	}
	// Two mutable i32: stop, then how many times remain before a check.
	variables := append([]byte{0x7f, 1, 0x41, 0, 0x0b, 0x7f, 1}, i32Const(checkEvery)...)
	variables = append(variables, 0x0b)
	for r := (&reader{b: module[header:]}); r.more(); {
		id := r.byte()
		content := r.bytes(r.u32())
		if r.err != nil {
			return nil, r.err
		}
		c := &reader{b: content}
		switch id {
		case sectionCustom:
			// The addresses in debug information would be wrong.
			if bytes.HasPrefix(c.bytes(c.u32()), []byte(".debug")) {
				continue
			}
		case sectionImport:
			for range c.u32() {
				c.bytes(c.u32())
				c.bytes(c.u32())
				if kind := c.byte(); kind != 0 {
					return nil, fmt.Errorf("import of kind %d", kind)
				}
				c.u32()
			}
		case sectionMemory:
			memory = c.u32() > 0
		case sectionGlobal:
			stop, added = c.u32(), true
			content = append(binary.AppendUvarint(nil, uint64(stop)+2), c.rest()...)
			content = append(content, variables...)
		case sectionExport:
			if !added {
				section(sectionGlobal, append([]byte{2}, variables...))
				added = true
			}
			content = binary.AppendUvarint(nil, uint64(c.u32())+1)
			content = append(content, c.rest()...)
			content = append(content, byte(len(stopGlobal)))
			content = append(content, stopGlobal...)
			content = append(content, 3) // a global
			content = binary.AppendUvarint(content, uint64(stop))
			exported = true
		case sectionCode:
			if !exported || !memory {
				return nil, errors.New("no exports, or no memory")
			}
			content = interruptCode(c, check(stop))
		}
		if c.err != nil {
			return nil, fmt.Errorf("section %d: %w", id, c.err)
		}
		section(id, content)
	}
	if !exported {
		return nil, errors.New("no exports")
	}
	return out, nil
}

func i32Const(v int64) []byte {
	out := []byte{0x41}
	for ; v > 63; v >>= 7 { // signed, unlike AppendUvarint
		out = append(out, byte(v&0x7f)|0x80)
	}
	return append(out, byte(v)) //nolint:gosec // less than 64
}

// check is the code that is added. It leaves the stack as it is.
func check(stop uint32) []byte {
	var out []byte
	global := func(op byte, index uint32) { out = binary.AppendUvarint(append(out, op), uint64(index)) }
	const get, set = 0x23, 0x24
	left := stop + 1
	global(get, left)
	out = append(out, 0x41, 1, 0x6b) // i32.const 1, i32.sub
	global(set, left)
	global(get, left)
	out = append(out,
		0x45, 0x04, 0x40, // i32.eqz, if
		0x41, 0, 0x40, 0, 0x1a) // i32.const 0, memory.grow, drop: goes through Go code
	out = append(out, i32Const(checkEvery)...)    //
	global(set, left)                             //
	global(get, stop)                             //
	return append(out, 0x04, 0x40, 0, 0x0b, 0x0b) // if, unreachable, end, end
}

// interruptCode rewrites the code section.
func interruptCode(r *reader, check []byte) []byte {
	functions := r.u32()
	out := make([]byte, 0, len(r.b)+len(r.b)/8)
	out = binary.AppendUvarint(out, uint64(functions))
	var body []byte
	for range functions {
		f := &reader{b: r.bytes(r.u32())}
		if r.err != nil {
			return nil
		}
		for range f.u32() { // local variables
			f.u32()
			f.byte()
		}
		start, done, calls := f.at, f.at, false
		body = append(append(body[:0], f.b[:start]...), check...)
		for f.more() {
			switch f.instruction() {
			case opLoop:
				body = append(append(body, f.b[done:f.at]...), check...)
				done = f.at
			case opCall, opCallIndirect:
				calls = true
			}
		}
		if !calls { // no recursion: not needed at the start
			body = append(body[:start], body[start+len(check):]...)
		}
		if f.err != nil {
			r.err = f.err
			return nil
		}
		body = append(body, f.b[done:]...)
		out = binary.AppendUvarint(out, uint64(len(body)))
		out = append(out, body...)
	}
	return out
}

// reader reads the binary format. Once err is set it reads zeros.
type reader struct {
	b   []byte
	at  int
	err error
}

func (r *reader) more() bool { return r.err == nil && r.at < len(r.b) }

func (r *reader) byte() byte {
	if !r.more() {
		r.fail(errTruncated)
		return 0
	}
	r.at++
	return r.b[r.at-1]
}

func (r *reader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *reader) bytes(n uint32) []byte {
	if r.err != nil || uint64(n) > uint64(len(r.b)-r.at) { //nolint:gosec // at is within b
		r.fail(errTruncated)
		return nil
	}
	r.at += int(n)
	return r.b[r.at-int(n) : r.at]
}

func (r *reader) rest() []byte {
	if r.err != nil {
		return nil
	}
	return r.b[r.at:]
}

func (r *reader) u32() uint32 {
	v, n := binary.Uvarint(r.rest())
	if n <= 0 || n > 5 || v > 1<<32-1 {
		r.fail(errTruncated)
		return 0
	}
	r.at += n
	return uint32(v)
}

// number skips a number of variable length, signed or not.
func (r *reader) number() {
	for range 10 {
		if r.byte() < 0x80 {
			return
		}
	}
	r.fail(errors.New("number too long"))
}

func (r *reader) numbers(n int) {
	for range n {
		r.number()
	}
}

const (
	opLoop         = 0x03
	opCall         = 0x10
	opCallIndirect = 0x11
	opMisc         = 0xfc
	opVector       = 0xfd
)

// instruction skips one instruction and returns its opcode.
func (r *reader) instruction() byte {
	op := r.byte()
	switch {
	case op == 0x02, op == opLoop, op == 0x04, // block, loop, if
		op == 0x0c, op == 0x0d, op == opCall, // br, br_if, call
		op >= 0x20 && op <= 0x26, // variables, tables
		op >= 0x3f && op <= 0x42, // memory.size, memory.grow, i32.const, i64.const
		op == 0xd2, op == 0xd0:   // ref.func, ref.null
		r.number()
	case op == opCallIndirect, op >= 0x28 && op <= 0x3e: // call_indirect, loads and stores
		r.numbers(2)
	case op == 0x0e: // br_table
		for range r.u32() {
			r.number()
			if r.err != nil {
				break
			}
		}
		r.number()
	case op == 0x1c: // select with types
		r.bytes(r.u32())
	case op == 0x43: // f32.const
		r.bytes(4)
	case op == 0x44: // f64.const
		r.bytes(8)
	case op == opMisc:
		r.misc()
	case op == opVector:
		r.vector()
	case op == 0x00, op == 0x01, op == 0x05, op == 0x0b, op == 0x0f, // unreachable, nop, else, end, return
		op == 0x1a, op == 0x1b, op == 0xd1, // drop, select, ref.is_null
		op >= 0x45 && op <= 0xc4: // arithmetic
	default:
		r.fail(fmt.Errorf("unknown instruction %#x", op))
	}
	return op
}

// misc skips what follows the prefix of saturating conversions and bulk
// memory operations.
func (r *reader) misc() {
	switch op := r.u32(); {
	case op <= 7: // conversions
	case op == 9, op == 11, op == 13, op >= 15 && op <= 17: // *.drop, memory.fill, table.grow, size, fill
		r.number()
	case op == 8, op == 10, op == 12, op == 14: // *.init, *.copy
		r.numbers(2)
	default:
		r.fail(fmt.Errorf("unknown instruction 0xfc %d", op))
	}
}

// vector skips what follows the prefix of vector instructions.
func (r *reader) vector() {
	switch op := r.u32(); {
	case op <= 11, op == 92, op == 93: // loads, stores
		r.numbers(2)
	case op == 12, op == 13: // v128.const, i8x16.shuffle
		r.bytes(16)
	case op >= 21 && op <= 34: // lanes
		r.byte()
	case op >= 84 && op <= 91: // loads and stores of lanes
		r.numbers(2)
		r.byte()
	case op <= 255:
	default:
		r.fail(fmt.Errorf("unknown instruction 0xfd %d", op))
	}
}
