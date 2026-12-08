// Package assets contains the fixed installers shipped with Terra and Luna.
package assets

import _ "embed"

//go:embed install.sh
var UnixInstaller string

//go:embed install.ps1
var WindowsInstaller string
