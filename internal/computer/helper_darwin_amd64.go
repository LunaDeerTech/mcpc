//go:build darwin && amd64 && computer_helper

package computer

import _ "embed"

//go:embed native/bin/helper-darwin-amd64
var macOSHelper []byte
