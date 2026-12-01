package fingerprint

import (
	"os"
	"runtime"
	"strings"
)

// Names a shell writes for itself. They flip between a fresh terminal, a
// shell that has cd'd, and a #!/bin/sh console-script trampoline, without
// the user changing anything. Excluded from the enumeration set only; a
// direct read of the value still records a per-variable dependency.
//
//	_      argv[0] of the last command; exec and the trampoline rewrite it
//	OLDPWD previous working directory; unset until the first cd, and reset by /bin/sh
//	PS1    interactive prompt; bash and zsh set it, /bin/sh drops it
//	PS2    continuation prompt; same interactive-only lifetime as PS1
//	PS4    xtrace prefix; set by an interactive or traced shell, dropped by /bin/sh
const (
	shellBookkeepingUnderscore = "_"
	shellBookkeepingOldPWD     = "OLDPWD"
	shellBookkeepingPS1        = "PS1"
	shellBookkeepingPS2        = "PS2"
	shellBookkeepingPS4        = "PS4"
)

// IsShellBookkeeping reports whether name is set by the shell for itself.
func IsShellBookkeeping(name string) bool {
	return shellBookkeepingName(name)
}

// TestInterpreterEnvValue is the value the test interpreter exposes for a
// name it adds when the starter did not export it. added is false for a
// name the starter already exported, and for every other name.
func TestInterpreterEnvValue(name string) (val string, set bool) {
	v, ok, added := interpreterAdded(name)
	if !added {
		return "", false
	}
	return v, ok
}

// shellBookkeepingName reports whether name is shell bookkeeping.
func shellBookkeepingName(name string) bool {
	switch name {
	case shellBookkeepingUnderscore, shellBookkeepingOldPWD,
		shellBookkeepingPS1, shellBookkeepingPS2, shellBookkeepingPS4:
		return true
	}
	return false
}

// PEP 538 (CPython 3.7+): in the C/POSIX locale, unless PYTHONCOERCECLOCALE
// is 0, the interpreter sets LC_CTYPE to C.UTF-8 (the first target
// setlocale is tried with) before user code runs. The target is chosen
// once per process and inherited, so a child started by an already-coerced
// interpreter keeps the value it was given.
//
// On macOS the Python interpreter links CoreFoundation, which writes
// __CF_USER_TEXT_ENCODING at startup when the name was not exported.
// ptc is a Go binary and does not, so a direct `ptc pytest` started from
// a stripped environment (cron, launchd, env -i) lacks the name while
// every test child has it. The enumeration set includes the name on
// darwin and never a value: the value depends on the uid and is not
// knowable from Go. A direct read records the variable unset, which
// misses against a stored value. That miss is the safe case for a Python
// build that does not link CoreFoundation.
const (
	coercedLocaleValue = "C.UTF-8"
	cfUserTextEncoding = "__CF_USER_TEXT_ENCODING"
	envPythonCoerce    = "PYTHONCOERCECLOCALE"
	envLCAll           = "LC_ALL"
	envLCCtype         = "LC_CTYPE"
	envLang            = "LANG"
)

func localeIsCOrPOSIX(val string, set bool) bool {
	if !set || val == "" || val == "C" || val == "POSIX" {
		return true
	}
	return false
}

// pythonCoercesLocale reports whether the test interpreter will run PEP 538
// coercion. LC_ALL wins over LC_CTYPE and LANG. An explicit
// PYTHONCOERCECLOCALE=0 disables it. PYTHONUTF8 changes the UTF-8 mode, not
// the coercion.
func pythonCoercesLocale() bool {
	if v, ok := os.LookupEnv(envPythonCoerce); ok && v == "0" {
		return false
	}
	if v, ok := os.LookupEnv(envLCAll); ok {
		return localeIsCOrPOSIX(v, true)
	}
	ctype, ctypeSet := os.LookupEnv(envLCCtype)
	lang, langSet := os.LookupEnv(envLang)
	return localeIsCOrPOSIX(ctype, ctypeSet) && localeIsCOrPOSIX(lang, langSet)
}

// testSeesLCCtype is the LC_CTYPE the test interpreter exposes.
// set is false when the test sees the variable unset.
func testSeesLCCtype() (val string, set bool) {
	if v, ok := os.LookupEnv(envLCCtype); ok {
		// Already exported, including a value PEP 538 just wrote. The test
		// inherits it; coercion does not overwrite a set LC_CTYPE.
		return v, true
	}
	if !pythonCoercesLocale() {
		return "", false
	}
	// CPython tries C.UTF-8 first (PEP 538). A platform whose setlocale
	// rejects it warns and keeps the C locale, so the test does not see
	// LC_CTYPE. That warning is the failure; the key stays on the target
	// every supported platform accepts.
	return coercedLocaleValue, true
}

// testSeesCFUserTextEncoding reports whether the test interpreter's
// environment contains __CF_USER_TEXT_ENCODING.
//
// Exported: the test inherits the value, on every platform.
// Absent on darwin: the name is present. CoreFoundation writes it when
// the interpreter starts, and ptc cannot know the value, so val is empty.
// Absent elsewhere: absent. A Python that does not link CoreFoundation
// would disagree; the direct-read path then records the variable unset
// and a stored value misses, which is a rerun, never a wrong hit.
func testSeesCFUserTextEncoding() (val string, set bool) {
	if v, ok := os.LookupEnv(cfUserTextEncoding); ok {
		return v, true
	}
	if runtime.GOOS != "darwin" {
		return "", false
	}
	return "", true
}

// interpreterAdded reports a name the test interpreter (or, on macOS, the
// process startup that precedes it) adds when the starter did not export it.
func interpreterAdded(name string) (val string, set, added bool) {
	switch name {
	case envLCCtype:
		v, ok := testSeesLCCtype()
		if _, exported := os.LookupEnv(envLCCtype); exported {
			return v, ok, false
		}
		return v, ok, ok
	case cfUserTextEncoding:
		// A direct read reports only what this process has. The name joins
		// the enumeration set on darwin (visibleTestEnvNames); reporting it
		// set here would store an empty value the test never saw.
		if v, ok := os.LookupEnv(cfUserTextEncoding); ok {
			return v, true, false
		}
		return "", false, false
	}
	return "", false, false
}

func skipEnvName(name, runtimeDir string, own map[string]struct{}) bool {
	if name == "" {
		return true
	}
	if _, mine := own[name]; mine {
		return true
	}
	if strings.HasPrefix(name, internalEnvPrefix) || strings.HasPrefix(name, "PTC_") {
		return true
	}
	if shellBookkeepingName(name) {
		return true
	}
	if name == "PYTHONPATH" {
		val := os.Getenv(name)
		if _, keep := cleanHookPythonPath(val, runtimeDir); !keep {
			return true
		}
	}
	return false
}

// visibleTestEnvNames returns the sorted names a test sees when it
// enumerates os.environ, after interpreter coercion and with shell
// bookkeeping removed.
func visibleTestEnvNames(runtimeDir string) []string {
	own := map[string]struct{}{}
	for _, k := range PTCOwnEnvKeys() {
		own[k] = struct{}{}
	}
	seen := map[string]struct{}{}
	var names []string
	add := func(name string) {
		if _, ok := seen[name]; ok || skipEnvName(name, runtimeDir, own) {
			return
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		add(name)
	}
	if v, set := testSeesLCCtype(); set && v != "" {
		add(envLCCtype)
	}
	if _, set := testSeesCFUserTextEncoding(); set {
		add(cfUserTextEncoding)
	}
	return names
}
