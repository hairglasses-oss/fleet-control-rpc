package journal

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func listen(t *testing.T) (*net.UnixConn, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "journal.sock")
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: p, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, p
}

func TestSendWritesNativeEntry(t *testing.T) {
	c, p := listen(t)
	if err := (Writer{Socket: p}).Send(`{"event":"deliver","verdict":"refused_excluded"}`+"\n", PriWarning); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := c.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	want := "MESSAGE={\"event\":\"deliver\",\"verdict\":\"refused_excluded\"}\nSYSLOG_IDENTIFIER=fleet-mesh\nPRIORITY=4\n"
	if got := string(buf[:n]); got != want {
		t.Fatalf("datagram = %q, want %q", got, want)
	}
}

func TestSendRefusesEmbeddedNewlineAndMissingSocket(t *testing.T) {
	_, p := listen(t)
	if err := (Writer{Socket: p}).Send("a\nPRIORITY=0", PriInfo); err == nil || !strings.Contains(err.Error(), "newline") {
		t.Fatalf("embedded newline: err = %v", err)
	}
	if err := (Writer{Socket: filepath.Join(t.TempDir(), "absent.sock")}).Send("x", PriInfo); err == nil {
		t.Fatal("missing socket: want an error")
	}
}
