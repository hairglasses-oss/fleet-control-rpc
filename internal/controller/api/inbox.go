package api

// inboxEnum passes only the three enum values; anything else (a socket path
// that slipped into a row) is reported as "none".
func inboxEnum(v string) string {
	switch v {
	case "uds", "tmux", "none":
		return v
	}
	return "none"
}
