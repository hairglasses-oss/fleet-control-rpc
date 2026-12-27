//go:build never

// Pins the controller's two third-party modules in go.mod until the store and
// controller lanes import them (modernc.org/sqlite, pure Go, WAL; the
// registry reader needs yaml.v3 for registry/hosts.yaml).
package model

import (
	_ "gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"
)
