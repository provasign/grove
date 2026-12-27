package native

import (
	"os"
	"sync"
)

// tsScriptLoader is what node runs with -e: it evaluates the resolver script
// from the file tsScriptEnv names. The script itself no longer fits on a
// Windows command line (32767 characters; it reached 34k with the
// compiler-declared pass, 2026-10-12: "The filename or extension is too
// long"). A direct eval runs in the -e module's scope, so require() still
// resolves typescript from node's working directory, exactly as when the
// script was the -e argument (the repo root, or the neutral directory in
// untrusted mode).
const tsScriptLoader = `eval(require('fs').readFileSync(process.env.GROVE_TS_SCRIPT, 'utf8'))`

var tsScriptFile struct {
	sync.Mutex
	path string
}

// tsScriptEnv returns the GROVE_TS_SCRIPT variable naming a private copy of
// the resolver script (privateScript). It is looked for once per process and
// written again if a cleaner removed it under a long-lived engine.
func tsScriptEnv() (string, error) {
	tsScriptFile.Lock()
	defer tsScriptFile.Unlock()
	if tsScriptFile.path != "" {
		if _, err := os.Stat(tsScriptFile.path); err == nil {
			return "GROVE_TS_SCRIPT=" + tsScriptFile.path, nil
		}
	}
	path, err := privateScript("grove-ts", ".js", tsScript)
	if err != nil {
		return "", err
	}
	tsScriptFile.path = path
	return "GROVE_TS_SCRIPT=" + tsScriptFile.path, nil
}
