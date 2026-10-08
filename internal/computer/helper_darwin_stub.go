//go:build darwin && !computer_helper

package computer

// Normal go build remains useful for development and cross compilation. Release
// builds explicitly require the signed native helper and computer_helper tag.
var macOSHelper []byte
