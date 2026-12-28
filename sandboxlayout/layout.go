// Package sandboxlayout holds the fixed layout and identity of every runner
// sandbox, shared by the runner's sandbox and the role templates.
package sandboxlayout

const (
	WorkDir    = "/work"
	LaunchDir  = "/launch"
	OutDir     = "/out"
	TmpDir     = "/tmp"
	CacheDir   = "/cache"
	HomeDir    = "/home/" + User
	User       = "agent"
	UID        = 1000
	GID        = 1000
	Hostname   = "seter"
	DNSForward = "169.254.0.53"

	RequestsDir    = "/requests"
	RunnerBinDir   = "/run/seter-bin"
	RequestClient  = RunnerBinDir + "/request"
	RequestWaitEnv = "SETER_REQUEST_WAIT"
	WorldDir       = "/world"
	WorldCommand   = "world"
	TrackerCommand = "tracker"

	ServicesDir    = "/run/seter"
	ServicesSocket = ServicesDir + "/services.sock"
)
