// Package journal writes single entries to the systemd journal over its native
// datagram socket, with no dependency beyond the standard library. It exists
// so short-lived fleet-mesh processes (`fleet-mesh send`, the MCP server) can
// put a line in the user journal under the same SYSLOG_IDENTIFIER as the relay
// unit, where the fleet's Alloy matcher reads it.
package journal

import (
	"errors"
	"fmt"
	"net"
	"strings"
)

// DefaultSocket is systemd-journald's native protocol socket.
const DefaultSocket = "/run/systemd/journal/socket"

// Priority values (syslog levels) used by fleet-mesh.
const (
	PriWarning = 4
	PriInfo    = 6
)

// Writer sends entries to one journald socket. The zero value uses
// DefaultSocket and identifier "fleet-mesh".
type Writer struct {
	Socket     string
	Identifier string
}

// Send writes one entry: MESSAGE (one line), SYSLOG_IDENTIFIER and PRIORITY.
// A message with a newline is refused rather than mangled; the native protocol
// would need the binary length-prefixed form for it, and fleet-mesh lines are
// single JSON lines. An unreachable socket is an error the caller may ignore:
// the journal line is evidence, never part of the operation's outcome.
func (w Writer) Send(message string, priority int) error {
	message = strings.TrimRight(message, "\n")
	if strings.ContainsRune(message, '\n') {
		return errors.New("journal: message has an embedded newline")
	}
	sock, ident := w.Socket, w.Identifier
	if sock == "" {
		sock = DefaultSocket
	}
	if ident == "" {
		ident = "fleet-mesh"
	}
	if strings.ContainsRune(ident, '\n') {
		return errors.New("journal: identifier has a newline")
	}
	payload := fmt.Sprintf("MESSAGE=%s\nSYSLOG_IDENTIFIER=%s\nPRIORITY=%d\n", message, ident, priority)
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(payload)); err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	return nil
}
