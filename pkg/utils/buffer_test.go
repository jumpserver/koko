package utils

import "testing"

func TestSyncBufferRetainsPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{"exact fit", 4, []string{"ab", "cd"}, "abcd"},
		{"oversized write", 4, []string{"abcdef"}, "abcd"},
		{"crosses limit", 4, []string{"ab", "cde", "f"}, "abcd"},
		{"unlimited", 0, []string{"ab", "cdef"}, "abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := NewMaxSizeBuffer(tc.limit)
			for _, part := range tc.writes {
				n, err := buf.Write([]byte(part))
				if n != len(part) || err != nil {
					t.Fatalf("Write(%q) = (%d, %v), want (%d, nil)", part, n, err, len(part))
				}
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("buffer = %q, want %q", got, tc.want)
			}
		})
	}
}
