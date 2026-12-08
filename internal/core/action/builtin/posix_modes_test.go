package builtin

import "runtime"

// posixModes is false on Windows, where files have no Unix permission bits
// (os.Stat reports 0666/0777): mode assertions only hold elsewhere.
var posixModes = runtime.GOOS != "windows"
