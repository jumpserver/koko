package model

import "testing"

func TestParseReplayVersion(t *testing.T) {
	for file, want := range map[string]ReplayVersion{
		"sid.cast.gz":        Version3,
		"sid.replay.mp4":     Version4,
		"sid.0.part.cast.gz": Version5,
		"sid.0.part.gz":      Version5,
		"sid.1.part.mp4":     Version5,
		"sid.replay.sig":     Version5,
		"sid.replay.json":    Version5,
	} {
		if got := ParseReplayVersion(file, UnKnown); got != want {
			t.Errorf("%s: got V%s, want V%s", file, got, want)
		}
	}
}
