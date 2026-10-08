//go:build darwin && arm64 && computer_helper

package computer

import _ "embed"

//go:embed native/bin/helper-darwin-arm64
var macOSHelper []byte
