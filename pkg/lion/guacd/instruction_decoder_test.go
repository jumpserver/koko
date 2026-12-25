package guacd

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestInstructionDecoderAcrossBuffers(t *testing.T) {
	blob := strings.Repeat("YWJj", 2048)
	// The first 16-byte buffer ends inside the first multibyte character.
	const first = "4.name,8.ab,;cd中🙂;"
	raw := first + "4.blob,1.0,8192." + blob + ";"
	d := NewInstructionDecoder(bufio.NewReaderSize(strings.NewReader(raw), 16))
	name, err := d.ReadInstruction()
	if err != nil {
		t.Fatal(err)
	}
	data, err := d.ReadInstruction()
	if err != nil || data.Opcode != "blob" || !slices.Equal(data.Args, []string{"0", blob}) {
		t.Fatalf("invalid blob instruction, err = %v", err)
	}
	if name.Opcode != "name" || !slices.Equal(name.Args, []string{"ab,;cd中🙂"}) || name.String() != first {
		t.Fatalf("unexpected name instruction: %v", name)
	}
	if data.ProtocolForm != raw[len(first):] {
		t.Fatal("missing original blob encoding")
	}
	if _, err := d.ReadInstruction(); err != io.EOF {
		t.Fatalf("got %v, want EOF", err)
	}
}

func TestInstructionLengthNormalization(t *testing.T) {
	inst, err := ParseInstructionString("4.sync,002.42;")
	if err != nil || inst.String() != "4.sync,2.42;" {
		t.Fatalf("unexpected encoding %q, err = %v", inst.String(), err)
	}
}

func TestInstructionDecoderErrors(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want error
	}{
		{"4.blob,1.0,4.YW", io.ErrUnexpectedEOF},
		{"2.a\xff;", ErrInstructionInvalidUTF8},
		{"000001.a;", ErrInstructionTooLong},
		{"8193.", ErrInstructionTooLong},
		{"8192." + strings.Repeat("🙂", 8192) + ";", ErrInstructionTooLong},
		{strings.Repeat("0.,", maxInstructionElements) + "0.;", ErrInstructionTooManyElements},
	} {
		_, err := NewInstructionDecoder(strings.NewReader(tc.raw)).ReadInstruction()
		if !errors.Is(err, tc.want) {
			t.Errorf("decoding %.20q: got %v, want %v", tc.raw, err, tc.want)
		}
	}
}
