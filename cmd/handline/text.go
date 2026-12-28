package main

// Everything handline says to a person is here, so that it can be
// translated in one place. Log lines are not: they are for whoever reads
// the logs, and say reasons only.

const name = "handline"

// serviceLabel names the background services: the LaunchAgents
// <serviceLabel>.serve and .term on macOS, the systemd user units
// <serviceLabel>-serve.service and -term.service on Linux.
const serviceLabel = name

// untag is how a tagged computer becomes the user's again.
const untag = `Sign it in as yourself without tags (tailscale up --advertise-tags= --force-reauth),
            or take the tags off in the admin console under Machines.`

var text = struct {
	Usage string

	// Errors common to the commands.
	BadArgs        string
	UnknownCommand string
	NoHome         string
	UnsafeHome     string
	RefusedPath    string
	BadConfig      string
	NotAnswering   string
	ControlFailed  string

	// serve and term.
	ServeRunning   string
	TermRunning    string
	ServeStarted   string
	WaitingForTS   string
	NeedsApproval  string
	IDEMissing     string
	IDEStarting    string
	IDEFailed      string
	TermDown       string
	TermStartError string

	// open-url.
	OpenURLBadArgs string
	OpenURLFailed  string

	// status.
	StatusRunning    string
	StatusNotRunning string
	StatusListening  string
	StatusListenNoTS string
	StatusNotListen  string
	StatusTS         string
	StatusTSTagged   string
	StatusTSDown     string
	StatusTerm       string
	StatusTermDown   string
	StatusIDE        map[string]string
	StatusFolders    string
	StatusNoFolders  string
	StatusDevices    string
	StatusDevicesBad string
	StatusHome       string
	StatusNoHome     string
	StatusStartHint  string

	// devices.
	DevicesNone        string
	DevicesApproved    string
	DevicesWaiting     string
	DevicesNoWaiting   string
	DevicesWaitingOff  string
	DevicesLine        string
	DevicesWaitingLine string
	DevicesAllowHint   string
	DevicesUnreadable  string
	AllowNeedsServe    string
	Allowed            string
	AlreadyApproved    string
	Removed            string
	RemovedEnded       string
	NoMatch            string
	NoWaitingMatch     string
	Ambiguous          string

	// folders.
	FoldersHeader  string
	FoldersDefault string
	FoldersNone    string
	FolderAdded    string
	FolderExists   string
	FolderRemoved  string
	FolderNotThere string
	FolderMissing  string
	FolderNotDir   string
	FolderNotAbs   string
	FoldersApplied string
	FoldersNextRun string

	// ide.
	IDEStatusManaged       string
	IDEStatusVersion       string
	IDEStatusConfig        string
	IDEStatusConfigMissing string
	IDEStatusPath          string
	IDEStatusMissing       string
	IDEInstallAsk          string
	IDEDownloading         string
	IDEVerifying           string
	IDEExtracting          string
	IDEInstalled           string
	IDEAlreadyInstalled    string
	IDEInstallFailed       string
	IDEInUse               string
	IDENextOpen            string
	IDEConfigOverride      string

	// up, down, uninstall.
	UpIntro                string
	UpAgain                string
	UpNoProgram            string
	UpAsRoot               string
	UpTempProgram          string
	UpVersionedProgram     string
	ServiceFailed          string
	NoSystemd              string
	NoUserManager          string
	UnsupportedOS          string
	LingerHint             string
	TSMissing              string
	TSDown                 string
	TSNeedsLogin           string
	TSNeedsAdmin           string
	TSStarting             string
	TSTagged               string
	TSRunning              string
	UpFoldersAsk           string
	UpFoldersPrompt        string
	UpIDEMissing           string
	UpIDEConfigMissing     string
	UpIDEInstallAsk        string
	UpFoldersNone          string
	UpFoldersSet           string
	UpFoldersKept          string
	UpStopped              string
	UpTermStarted          string
	UpTermRestarted        string
	UpTermSame             string
	UpTermKept             string
	UpTermEnding           string
	UpTermOutside          string
	UpTermNoAnswer         string
	UpTermSilent           string
	UpTermSilentEnding     string
	UpServeStarted         string
	UpServeRestarted       string
	UpServeOutside         string
	UpServeNoAnswer        string
	PortInUse              string
	FDABlocked             string
	UpAsking               string
	UpAllowLater           string
	UpNoWait               string
	UpWaitDevice           string
	WaitAsks               string
	AllowAsk               string
	WaitDeclined           string
	WaitStopped            string
	WaitApprovedElsewhere  string
	AllowNoTTY             string
	AllowNoneWaiting       string
	AllowWaiting           string
	YesOrNo                string
	NothingChanged         string
	DownNotRunning         string
	DownAsk                string
	DownRefused            string
	DownAskUnknown         string
	DownRefusedUnknown     string
	DownPlistRemoved       string
	DownUnitDisabled       string
	DownDone               string
	DownEnded              string
	DownAgain              string
	OutsideServe           string
	OutsideTerm            string
	UninstallIntro         string
	UninstallState         string
	UninstallShells        string
	UninstallShellsUnknown string
	UninstallNotOurs       string
	UninstallKeeps         string
	UninstallKeepsBrew     string
	UninstallNothing       string
	UninstallAsk           string
	UninstallRefused       string
	UninstallRemoved       string
	UninstallStateKept     string
	UninstallStateFailed   string
	StatusPortInUse        string
	StatusListenError      string
	StatusBlocked          string
	StatusAsking           string

	Version string
}{
	Usage: `handline: files, terminals and VS Code from this computer, on your own devices, over Tailscale.

Usage:
  handline up [--yes]                   set up and start the background service; again after an update
  handline down [--yes]                 stop it; it no longer starts at login
  handline uninstall [--yes]            remove the service and handline's state
  handline status                       what is running, and who may connect
  handline devices                      approved devices, and devices waiting for approval
  handline devices allow                approve the device that is waiting
  handline devices allow <name|id>      approve a waiting device
  handline devices remove <name|id>     take a device's approval away; ends what it has open
  handline folders                      folders the app's Files may read and write
  handline folders add <path>           add a folder
  handline folders remove <path>        remove a folder
  handline ide [status]                 show which code-server handline uses
  handline ide install [--version <tag>] [--yes]
                                        install code-server into ~/.handline/ide
  handline ide upgrade [--yes]          update handline's code-server to the latest release
  handline serve                        run the service in this terminal (handline up runs it for you)
  handline term                         run the terminal service (handline up runs it for you)
  handline open-url <url>               hand a URL from a shell to the app (the shells' BROWSER)
  handline version                      print the version

State is kept in ~/.handline, or in HANDLINE_HOME.
`,

	BadArgs:        "handline %s: %s\nRun 'handline help' for usage.\n",
	UnknownCommand: "handline: unknown command %q\nRun 'handline help' for usage.\n",
	NoHome:         "handline: cannot find a folder for handline's state: %v\n",
	UnsafeHome:     "handline: refusing to use %s: %s.\nIt must be a folder of yours that nobody else can change.\n",
	RefusedPath:    "handline: refusing to use %s: %s.\n",
	BadConfig:      "handline: %v\nFix or remove the file and try again.\n",
	NotAnswering:   "handline: the service is running but does not answer. Try again, or restart it.\n",
	ControlFailed:  "handline: the service could not do that: %v\n",

	ServeRunning:   "handline serve is already running.\n",
	TermRunning:    "handline term is already running.\n",
	ServeStarted:   "handline serve: started",
	WaitingForTS:   "waiting for Tailscale",
	NeedsApproval:  "This device is not allowed on the computer yet. On the computer, run: handline devices allow",
	IDEMissing:     "code-server is not installed on the computer.",
	IDEStarting:    "VS Code is still starting on the computer. Try again in a moment.",
	IDEFailed:      "VS Code could not be started on the computer. See its log there.",
	TermDown:       "The terminal service is not running on the computer.",
	TermStartError: "could not start the terminal service: %v",

	OpenURLBadArgs: "handline open-url: give one http or https URL.\n",
	OpenURLFailed:  "handline open-url: the terminal service could not be reached.\n",

	StatusRunning:    "Service:    running (pid %d), version %s\n",
	StatusNotRunning: "Service:    not running\n",
	StatusListening:  "Listening:  %s (tailnet only)\n",
	StatusListenNoTS: "Listening:  %s, but nothing gets through until Tailscale is back\n",
	StatusNotListen:  "Listening:  not yet: waiting for Tailscale\n",
	StatusTS:         "Tailscale:  connected, as %q\n",
	StatusTSTagged: `Tailscale:  connected, as %q, but tagged. A tagged computer belongs to no one, so
            handline cannot tell that a device is yours, and lets nobody in.
            ` + untag + `
`,
	StatusTSDown:   "Tailscale:  not connected\n",
	StatusTerm:     "Terminal:   running, %d shell(s) open\n",
	StatusTermDown: "Terminal:   not running\n",
	StatusIDE: map[string]string{
		"ready":    "VS Code:    ready\n",
		"idle":     "VS Code:    starts when first opened\n",
		"starting": "VS Code:    starting\n",
		"failed":   "VS Code:    could not be started; see %s\n",
		"missing":  "VS Code:    code-server is not installed; files and terminals work without it (run 'handline ide install')\n",
	},
	StatusFolders:    "Folders:    %s\n",
	StatusNoFolders:  "Folders:    none: the app's Files shows nothing\n",
	StatusDevices:    "Devices:    %d approved, %d waiting ('handline devices' lists them)\n",
	StatusDevicesBad: "Devices:    none approved: devices.json cannot be read (%v)\n",
	StatusHome:       "State:      %s\n",
	StatusNoHome:     "State:      none (there is no %s)\n",
	StatusStartHint:  "\nStart it with 'handline up'.\n",

	DevicesNone:        "No device is approved yet. Open the app on your device and choose this computer; it will then be listed here as waiting.\n",
	DevicesApproved:    "Approved:\n",
	DevicesWaiting:     "Waiting for approval:\n",
	DevicesNoWaiting:   "No device is waiting.\n",
	DevicesWaitingOff:  "Devices waiting for approval are listed only while the service runs.\n",
	DevicesLine:        "  %-28s %s  (approved %s)\n",
	DevicesWaitingLine: "  %-28s %s  (last asked %s)\n",
	DevicesAllowHint:   "\nApprove one with: handline devices allow <name or id>\n",
	DevicesUnreadable:  "devices.json cannot be read, so no device is approved: %v\nFix or remove the file; nothing will be written over it.\n",
	AllowNeedsServe:    "The service is not running, so no device can be waiting. Start it with 'handline up', open the app on the device, then run this again.\n",
	Allowed:            "Approved %s (%s). It can connect now.\n",
	AlreadyApproved:    "%s (%s) is already approved.\n",
	Removed:            "Removed %s (%s). It can no longer connect.\n",
	RemovedEnded:       "Removed %s (%s), and ended %d open connection(s).\n",
	NoMatch:            "No approved device is called %q. 'handline devices' lists them.\n",
	NoWaitingMatch:     "No waiting device is called %q. 'handline devices' lists them; open the app on the device first.\n",
	Ambiguous:          "More than one device is called %q. Use its id instead; 'handline devices' lists them.\n",

	FoldersHeader:  "The app's Files may read and write in:\n",
	FoldersDefault: "  %s  (your home folder, the default)\n",
	FoldersNone:    "No folders: the app's Files shows nothing. Add one with 'handline folders add <path>'.\n",
	FolderAdded:    "Added %s.\n",
	FolderExists:   "%s is listed already.\n",
	FolderRemoved:  "Removed %s.\n",
	FolderNotThere: "%s is not listed. 'handline folders' lists them.\n",
	FolderMissing:  "%s does not exist.\n",
	FolderNotDir:   "%s is not a folder.\n",
	FolderNotAbs:   "%q: give a path to a folder.\n",
	FoldersApplied: "The running service uses the new list at once.\n",
	FoldersNextRun: "The service will use it when it starts.\n",

	IDEStatusManaged:       "Code-server: %s (managed install in %s)\n",
	IDEStatusVersion:       "Code-server: %s (managed install in %s, version %s)\n",
	IDEStatusConfig:        "Code-server: %s (set in config.json)\n",
	IDEStatusConfigMissing: "Code-server: %s (set in config.json) is not installed\n",
	IDEStatusPath:          "Code-server: %s (found on PATH)\n",
	IDEStatusMissing:       "Code-server: not installed; run 'handline ide install'\n",
	IDEInstallAsk:          "Install code-server %s (%s) into %s? [Y/n] ",
	IDEDownloading:         "Downloading code-server %s (%s)…\n",
	IDEVerifying:           "Verifying SHA-256…\n",
	IDEExtracting:          "Extracting…\n",
	IDEInstalled:           "Installed code-server %s.\n",
	IDEAlreadyInstalled:    "code-server %s is already installed.\n",
	IDEInstallFailed:       "handline: could not install code-server: %v\n",
	IDEInUse:               "VS Code is currently running on the previous version; run 'handline up' to restart it on the new version.\n",
	IDENextOpen:            "Handline will use the new version the next time you open the IDE.\n",
	IDEConfigOverride:      "Note: config.json sets codeServer (%s), which overrides the managed install in ~/.handline/ide.\n",

	UpIntro: `handline up sets up this computer for the Handline app:
  - a background service that runs as you, without sudo, and starts at login
    (%s: %s and %s)
  - only your own devices on Tailscale get in, and each one only after you
    allow it here; nothing else can connect
  - a device you allow can do what you can do on this computer: its terminal
    and VS Code run as you, and are not limited to any folders
  - the app's Files shows only the folders you choose
  - its settings and the list of allowed devices are in %s
To stop it: handline down. To remove it all: handline uninstall.

`,
	UpAgain:            "handline is set up already; updating the background service to %s.\n\n",
	UpAsRoot:           "handline: run 'handline up' as yourself, without sudo: the service runs as you.\n",
	UpNoProgram:        "handline: cannot tell where this program is: %v\n",
	UpTempProgram:      "handline: this handline is in a temporary folder (%s), which goes away.\nInstall it first (brew install, or go install), then run 'handline up' from there.\n",
	UpVersionedProgram: "handline: this handline runs from a versioned folder (%s), which the next upgrade removes.\nRun it by the path your package manager links, e.g. $(brew --prefix)/bin/handline up.\n",
	ServiceFailed:      "handline: the service manager could not do that: %v\n",
	NoSystemd:          "systemd is not available, so handline cannot run in the background here. Run 'handline serve' yourself instead, e.g. in tmux.",
	NoUserManager: `systemd does not run your services in this session, so handline cannot run in the
background from here (systemctl --user: %s).
If you became this user with su or sudo, log in as them directly instead, for example over
SSH, and run this again. Where that is not possible, run 'handline serve' yourself, e.g. in tmux.`,
	UnsupportedOS: "handline up works on macOS and Linux, not %s",
	LingerHint: `
IMPORTANT: when you log out of this computer, systemd stops handline and every shell in it.
To keep it running, run this once:

  loginctl enable-linger

(If that is refused: sudo loginctl enable-linger %s)
`,
	TSMissing:    "Tailscale:  not installed. Install it from https://tailscale.com/download and sign in;\n            the service waits for it.\n\n",
	TSDown:       "Tailscale:  not running. Start it (on a Mac: open the Tailscale app and turn it on;\n            on Linux: sudo systemctl start tailscaled, then tailscale up). The service waits for it.\n\n",
	TSNeedsLogin: "Tailscale:  signed out. Sign in (the Tailscale app, or tailscale login); the service waits for it.\n\n",
	TSNeedsAdmin: "Tailscale:  this computer waits for your tailnet admin to approve it. The service waits for it.\n\n",
	TSStarting:   "Tailscale:  starting.\n\n",
	TSTagged: `Tailscale:  this computer (%q) is tagged (%s). A tagged computer belongs to no one,
            so handline cannot tell that a device is yours, and lets nobody in.
            ` + untag + `

`,
	TSRunning:          "Tailscale:  connected, as %q (%s)\n\n",
	UpFoldersAsk:       "Which folders should the app's Files show? Press Enter for your home folder (%s),\nor give folders separated by commas. 'handline folders' changes this later.\n",
	UpFoldersPrompt:    "Folders: ",
	UpIDEMissing:       "code-server is not installed; install it later with 'handline ide install'.\n",
	UpIDEConfigMissing: "code-server is not installed at the path set by codeServer in config.json (%s);\nfix or remove codeServer in config.json (it overrides ~/.handline/ide).\n",
	UpIDEInstallAsk:    "code-server is not installed (needed for the VS Code IDE; Files and Terminal work without it).\nInstall code-server %s (%s) into %s? [Y/n] ",
	UpFoldersNone:      "Give at least one folder, or press Enter for your home folder.\n",
	UpFoldersSet:       "Folders:    %s\n",
	UpFoldersKept:      "Folders:    %s (as before; 'handline folders' changes them)\n",
	UpStopped:          "Stopped. Nothing was installed.\n",
	UpTermStarted:      "Terminal:   started\n",
	UpTermRestarted:    "Terminal:   restarted on this version\n",
	UpTermSame:         "Terminal:   running this version, %d shell(s) open\n",
	UpTermKept: `Terminal:   left running on %s, so that its %d open shell(s) stay.
            'handline up --restart-terminal' replaces it and ends the %d shell(s).
`,
	UpTermEnding:   "Terminal:   ending %d open shell(s) to replace the terminal service\n",
	UpTermOutside:  "Terminal:   one started earlier runs (pid %d, %d shell(s) open); the service takes over\n            when it ends. 'handline up --restart-terminal' ends it now.\n",
	UpTermNoAnswer: "Terminal:   started, but does not answer yet; see %s\n",
	UpTermSilent: `Terminal:   running (pid %d) but does not answer, so it is left: it may hold open shells.
            'handline up --restart-terminal' replaces it and ends any shells it holds.
`,
	UpTermSilentEnding: "Terminal:   replacing one that does not answer (pid %d); any shells it holds end\n",
	UpServeStarted:     "Service:    started\n",
	UpServeRestarted:   "Service:    restarted on this version\n",
	UpServeOutside:     "Service:    a handline serve you started yourself runs (pid %d). The background service\n            takes over when you stop that one (Ctrl-C where it runs).\n",
	UpServeNoAnswer:    "handline: the service was started but does not answer. See %s\n",
	PortInUse: `
Port %d on this computer's Tailscale address is taken by another program, so the app
cannot reach handline. See which one with:
  lsof -nP -iTCP:%d -sTCP:LISTEN
and stop it; handline takes the port as soon as it is free.
`,
	FDABlocked: `
macOS does not let handline read: %s
The app shows these folders as empty until you allow it. If you clicked Don't Allow,
open System Settings > Privacy & Security > Files & Folders and allow handline there.
If handline is not listed there, or for broader access, add it under
System Settings > Privacy & Security > Full Disk Access, with the + button, then Cmd-Shift-G and
  %s
Then run 'handline up' again. Everything else works without it.
`,
	UpAsking: `
macOS is asking on this computer's screen whether handline may read %s.
Answer it there; until then the app cannot open that folder.
`,
	UpAllowLater: "\nWhen Tailscale is ready, open the app on your iPhone or iPad and choose this computer,\nthen allow the device here with: handline devices allow\n",
	UpNoWait:     "\nNow open the app on your iPhone or iPad and choose %q. Then allow the device\nhere with: handline devices allow\n",
	UpWaitDevice: "\nNow open the app on your iPhone or iPad, sign in to Tailscale and choose %q.\nWaiting for it to ask... (Ctrl-C stops waiting; the service keeps running)\n",
	WaitAsks:     "\n%s (Tailscale ID %s) asks to connect.\n",
	AllowAsk:     "Allow %s? [Y/n] ",
	WaitDeclined: "Not allowed. %s can ask again; still waiting for a device... (Ctrl-C stops)\n",
	WaitStopped: `Stopped waiting. The service keeps running.
When your device has asked, allow it with: handline devices allow
`,
	WaitApprovedElsewhere:  "A device was allowed elsewhere.\n",
	AllowNoTTY:             "%s is waiting. To allow it, run:\n  handline devices allow %s\n",
	AllowNoneWaiting:       "No device is waiting. Open the app on the device and choose this computer, then run this again.\n",
	AllowWaiting:           "No device is waiting yet. Open the app on the device and choose this computer.\nWaiting for it to ask... (Ctrl-C stops waiting)\n",
	YesOrNo:                "Please answer y or n.\n",
	NothingChanged:         "Nothing was changed.\n",
	DownNotRunning:         "handline's background service is not running.\n",
	DownAsk:                "Stopping handline ends %d open shell(s). Stop it anyway? [y/N] ",
	DownRefused:            "handline: stopping would end %d open shell(s). Run 'handline down --yes' to stop it anyway.\n",
	DownAskUnknown:         "The terminal service runs but does not answer, so it is not known whether shells are open.\nStopping handline ends any it holds. Stop it anyway? [y/N] ",
	DownRefusedUnknown:     "handline: the terminal service runs but does not answer, so it is not known whether shells are open;\nstopping would end any it holds. Run 'handline down --yes' to stop it anyway.\n",
	DownPlistRemoved:       "Removed %s, which would have started it at the next login.\n",
	DownUnitDisabled:       "Made sure %s is disabled, so that it does not start at login.\n",
	DownDone:               "Stopped handline's background service. It no longer starts at login.\n",
	DownEnded:              "Ended %d shell(s).\n",
	DownAgain:              "Start it again with: handline up\n",
	OutsideServe:           "A handline serve started by hand still runs (pid %d); stop it where it runs.\n",
	OutsideTerm:            "A terminal service started by hand still runs (pid %d), with its shells.\n",
	UninstallIntro:         "handline uninstall stops handline and removes:\n",
	UninstallState:         "  %s: allowed devices, folders, logs, and VS Code's settings and extensions (%s)\n",
	UninstallShells:        "It ends %d open shell(s).\n",
	UninstallShellsUnknown: "The terminal service does not answer, so it is not known whether shells are open; any it holds end.\n",
	UninstallNotOurs:       "It leaves %s: handline did not make that folder, so it is yours to remove.\n",
	UninstallKeeps:         "The handline program itself stays: %s\n",
	UninstallKeepsBrew:     "The handline program itself stays; remove it with: brew uninstall %s\n",
	UninstallNothing:       "There is nothing to remove.\n",
	UninstallAsk:           "Remove all this? [y/N] ",
	UninstallRefused:       "handline: run 'handline uninstall --yes' to remove all this.\n",
	UninstallRemoved:       "Removed %s\n",
	UninstallStateKept:     "Left %s, which those still use. Stop them and run 'handline uninstall' again.\n",
	UninstallStateFailed:   "handline: could not remove %s: %v\n",
	StatusPortInUse:        "Listening:  no: port %d is taken by another program (lsof -nP -iTCP:%d -sTCP:LISTEN)\n",
	StatusListenError:      "Listening:  no: %s\n",
	StatusBlocked:          "Blocked:    macOS does not let handline read %s (Files & Folders / Full Disk Access; see 'handline up')\n",
	StatusAsking:           "Asking:     macOS is asking on this computer's screen whether handline may read %s; answer it there\n",

	Version: "handline %s\n",
}
