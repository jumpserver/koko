package localcommand

import (
	"io"
	"os"
	"testing"
)

func TestWithExtraFiles(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// Keep cat attached to the PTY after it reads the inherited descriptor.
	cmd, err := New("/bin/cat", []string{"/dev/fd/3", "-"}, WithExtraFiles(r))
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer cmd.Close()
	const want = "through fd 3"
	if _, err := io.WriteString(w, want); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(cmd, buf); err != nil || string(buf) != want {
		t.Fatalf("read from child PTY: %q, %v", buf, err)
	}
}
