package guacd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// These limits mirror the limits used by libguac's instruction parser. The
// byte limit accounts for the worst-case UTF-8 representation of the maximum
// number of Unicode codepoints.
const (
	maxInstructionElementCodepoints = 8192
	maxInstructionLengthDigits      = 5
	maxInstructionElements          = 128
	maxInstructionBytes             = maxInstructionElementCodepoints * utf8.UTFMax
)

// InstructionDecoder incrementally reads Guacamole instructions from a
// stream. A decoder must be reused when the supplied reader is not already
// buffered, as it may buffer bytes belonging to the next instruction.
type InstructionDecoder struct {
	reader *bufio.Reader
	raw    []byte
}

func NewInstructionDecoder(reader io.Reader) *InstructionDecoder {
	if buffered, ok := reader.(*bufio.Reader); ok {
		return &InstructionDecoder{reader: buffered}
	}
	return &InstructionDecoder{reader: bufio.NewReader(reader)}
}

// ReadInstruction reads exactly one instruction according to the Guacamole
// grammar:
//
//	LENGTH.VALUE[,LENGTH.VALUE...];
//
// Lengths count Unicode codepoints rather than UTF-8 bytes. io.EOF is returned
// only when no byte of a new instruction has been read. A truncated instruction
// returns an error that matches io.ErrUnexpectedEOF.
func (d *InstructionDecoder) ReadInstruction() (Instruction, error) {
	d.raw = d.raw[:0]
	// Offsets fit in uint16 because maxInstructionBytes is 32 KiB.
	var elements [maxInstructionElements]struct{ start, end uint16 }
	canonical := true
	for i := range elements {
		prefix := len(d.raw)
		elementLength, err := d.readElementLength()
		if err != nil {
			return Instruction{}, err
		}
		// String() historically removes leading zeros in length prefixes.
		if d.raw[prefix] == '0' && len(d.raw)-prefix > 2 {
			canonical = false
		}
		elements[i].start = uint16(len(d.raw))
		if err := d.readElement(elementLength); err != nil {
			return Instruction{}, err
		}
		elements[i].end = uint16(len(d.raw))

		terminator, err := d.readByte()
		if err != nil {
			return Instruction{}, wrapUnexpectedEOF(ErrInstructionBadTerminator, err)
		}

		switch terminator {
		case ByteCommaDelimiter:
			continue
		case ByteSemicolonDelimiter:
			// Keep one immutable copy of the wire data. Callers may retain
			// both the instruction and its arguments across subsequent reads.
			raw := string(d.raw)
			inst := Instruction{Opcode: raw[elements[0].start:elements[0].end]}
			if canonical {
				inst.ProtocolForm = raw
			}
			if i > 0 {
				inst.Args = make([]string, i)
				for j, arg := range elements[1 : i+1] {
					inst.Args[j] = raw[arg.start:arg.end]
				}
			}
			return inst, nil
		default:
			return Instruction{}, fmt.Errorf("%w: got %q",
				ErrInstructionBadTerminator, terminator)
		}
	}
	return Instruction{}, fmt.Errorf("%w: maximum is %d", ErrInstructionTooManyElements, maxInstructionElements)
}

func (d *InstructionDecoder) readElementLength() (int, error) {
	length := 0
	digits := 0

	for {
		current, err := d.readByte()
		if err != nil {
			// An entirely empty stream is the normal end-of-stream condition.
			if errors.Is(err, io.EOF) && len(d.raw) == 0 {
				return 0, io.EOF
			}
			return 0, wrapUnexpectedEOF(ErrInstructionMissDot, err)
		}

		if current == ByteDotDelimiter {
			if digits == 0 {
				return 0, fmt.Errorf("%w: empty length prefix", ErrInstructionBadDigit)
			}
			return length, nil
		}

		if current == ByteCommaDelimiter || current == ByteSemicolonDelimiter {
			return 0, fmt.Errorf("%w: got %q", ErrInstructionMissDot, current)
		}
		if current < '0' || current > '9' {
			return 0, fmt.Errorf("%w: got %q", ErrInstructionBadDigit, current)
		}

		digits++
		if digits > maxInstructionLengthDigits {
			return 0, fmt.Errorf("%w: length prefix exceeds %d digits",
				ErrInstructionTooLong, maxInstructionLengthDigits)
		}

		length = length*10 + int(current-'0')
		if length > maxInstructionElementCodepoints {
			return 0, fmt.Errorf("%w: element length %d exceeds %d codepoints",
				ErrInstructionTooLong, length, maxInstructionElementCodepoints)
		}
	}
}

func (d *InstructionDecoder) readElement(length int) error {
	for length > 0 {
		// ASCII runs (notably base64 blobs) have one byte per codepoint.
		// Peek only available bytes to avoid blocking on the next packet.
		buf, _ := d.reader.Peek(min(length, d.reader.Buffered()))
		n := 0
		for n < len(buf) && buf[n] < utf8.RuneSelf {
			n++
		}
		if n > 0 {
			if len(d.raw)+n > maxInstructionBytes {
				return fmt.Errorf("%w: maximum is %d bytes", ErrInstructionTooLong, maxInstructionBytes)
			}
			d.raw = append(d.raw, buf[:n]...)
			_, _ = d.reader.Discard(n)
			length -= n
			continue
		}

		// ReadRune handles refills and UTF-8 sequences split across reads.
		current, size, err := d.reader.ReadRune()
		if err != nil {
			return wrapUnexpectedEOF(ErrInstructionBadContent, normalizeReadError(err, len(d.raw)))
		}
		if len(d.raw)+size > maxInstructionBytes {
			return fmt.Errorf("%w: maximum is %d bytes", ErrInstructionTooLong, maxInstructionBytes)
		}
		if current == utf8.RuneError && size == 1 {
			return ErrInstructionInvalidUTF8
		}
		d.raw = utf8.AppendRune(d.raw, current)
		length--
	}
	return nil
}

func (d *InstructionDecoder) readByte() (byte, error) {
	current, err := d.reader.ReadByte()
	if err != nil {
		return 0, normalizeReadError(err, len(d.raw))
	}
	if len(d.raw) >= maxInstructionBytes {
		return 0, fmt.Errorf("%w: maximum is %d bytes", ErrInstructionTooLong, maxInstructionBytes)
	}
	d.raw = append(d.raw, current)
	return current, nil
}

func normalizeReadError(err error, bytesRead int) error {
	if errors.Is(err, io.EOF) && bytesRead > 0 {
		return io.ErrUnexpectedEOF
	}
	return err
}

func wrapUnexpectedEOF(parseErr, readErr error) error {
	if errors.Is(readErr, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", parseErr, readErr)
	}
	return readErr
}
