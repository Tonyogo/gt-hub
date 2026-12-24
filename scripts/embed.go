package scripts

import (
	"bytes"
	_ "embed"
)

//go:embed install-gt.sh
var installSh []byte

//go:embed install-gt.ps1
var installPs1 []byte

// ReadInstallerScript returns a copy of an embedded installer script by whitelisted filename.
func ReadInstallerScript(filename string) ([]byte, bool) {
	switch filename {
	case "install-gt.sh":
		return bytes.Clone(installSh), true
	case "install-gt.ps1":
		return bytes.Clone(installPs1), true
	default:
		return nil, false
	}
}
