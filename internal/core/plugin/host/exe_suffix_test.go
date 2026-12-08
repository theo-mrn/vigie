package host

import "runtime"

// exeSuffix is ".exe" on Windows, where executables need it.
var exeSuffix = map[bool]string{true: ".exe"}[runtime.GOOS == "windows"]
