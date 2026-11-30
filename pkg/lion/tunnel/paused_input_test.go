package tunnel

import (
	"testing"

	"github.com/jumpserver/koko/pkg/lion/guacd"
)

func TestPauseInFlightReleases(t *testing.T) {
	var input desktopInput
	input.observe(guacd.NewInstruction("key", "65505", "1"), false)
	input.observe(guacd.NewInstruction("mouse", "10", "20", "1"), false)
	// Releases may arrive after Koko pauses but before Luna sees session_pause.
	input.observe(guacd.NewInstruction("key", "65505", "0"), true)
	input.observe(guacd.NewInstruction("key", "97", "1"), true)
	input.observe(guacd.NewInstruction("key", "97", "0"), true)
	input.observe(guacd.NewInstruction("mouse", "50", "60", "0"), true)
	var got []guacd.Instruction
	for range 2 {
		err := input.resume(func(i guacd.Instruction) error { got = append(got, i); return nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[0].String() != "3.key,5.65505,1.0;" || got[1].String() != "5.mouse,2.10,2.20,1.0;" {
		t.Fatalf("unexpected input on resume: %v", got)
	}
}
