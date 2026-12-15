package layout

import (
	"log/slog"

	identity "github.com/openabstractions/abstraction-identity"
)

// init registers the machine's development trust list folder with
// identity, so every OA process that links layout verifies
// development-signed images against the same list from its first decision.
func init() {
	identity.SetDevTrustFolderSource(machineDevTrust)
	identity.SetInstallFolderSource(machineInstallFolder)
}

// machineInstallFolder is OA's per-machine install folder, ProgramFiles\OpenAbstractions
// on Windows, or empty where there is none.
func machineInstallFolder() string {
	programs, err := ProgramFiles()
	if err != nil {
		return ""
	}
	return join(Current().GOOS, programs, "OpenAbstractions")
}

// machineDevTrust is the machine location's development trust list folder,
// or empty with one log line when layout gives no machine location.
func machineDevTrust() string {
	machine, err := ResolveMachine(Current())
	if err != nil {
		slog.Warn("identity: no machine location; development-signed images read as unsigned", "error", err)
	}
	return machine.DevTrust
}
