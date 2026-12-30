//go:build linux || darwin

package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/service"
	"github.com/weside-ai/weside-cli/internal/ui"
)

func crewService() (*service.Service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("finding home dir: %w", err)
	}
	return service.New(home, version, func(apiURL string) (string, error) {
		return auth.NewStorage(apiURL).Account()
	}), nil
}

var crewServiceCmd = &cobra.Command{
	Use:   "service",
	Short: "Keep a crew's board up to date in the background",
	Long: `Keep a crew's board up to date in the background: one small program that runs the
crew's collector and a carrier ("crew serve") for each of its circles, and starts
with the computer where the system allows it.

It is there only after "install", uses the weside sign-in of this machine, and sends
only for the account that was signed in then.`,
}

var (
	serviceCrewDir string
	serviceKeepEnv []string
	serviceAtBoot  bool
)

var crewServiceInstallCmd = &cobra.Command{
	Use:   "install --crew-dir <dir> --state-dir <dir> [--keep-env <NAME>]... -- <command> [args...]",
	Short: "Register the crew of this machine and start the service",
	Long: `Register the crew of this machine and start the service. The command after -- writes
the crew's documents into the state directory; it runs as long as the service does.

Run it again to give it new values. After "crew service stop" it stores them and
stays stopped.

The programs get HOME, PATH and LANG of this shell and nothing else. --keep-env adds a
variable that is set here; possible are ` + strings.Join(service.KeptNames, ", ") + `.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.ArgsLenAtDash() != 0 {
			return errors.New("the command that writes the crew's documents follows after --")
		}
		if err := requireSafeTransport(GetAPIURL()); err != nil {
			return err
		}
		s, err := crewService()
		if err != nil {
			return err
		}
		err = s.Install(cmd.Context(), &service.InstallOptions{
			Folder: serviceCrewDir, StateDir: crewStateDir, Command: args, KeepEnv: serviceKeepEnv,
			APIURL: GetAPIURL(), Program: ownProgram(), LookupEnv: os.LookupEnv,
		}, safeWriter{cmd.OutOrStdout()})
		if err != nil && !errors.Is(err, service.ErrNotStarted) {
			return err
		}
		// Its first document may take a minute, so a fault here is no failed install.
		printServiceStatus(cmd.OutOrStdout(), s.Status(cmd.Context()))
		return err
	},
}

// safeWriter shows terminal controls instead of sending them.
type safeWriter struct{ w io.Writer }

func (s safeWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(s.w, ui.SafeText(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

const detachedNote = "A program that had detached itself goes on: a coordinator, an update run or a measurement that was under way."

var crewServiceStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the service until you start it again",
	Long: `Stop the service and everything it started. It stays stopped until "crew service
start", also when the computer restarts or the service is installed again.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		if err := s.Stop(); err != nil {
			return err
		}
		_, _ = ui.Fprintf(cmd.OutOrStdout(), "Stopped. Nothing is sent until you run: weside crew service start\n%s\n", detachedNote)
		return nil
	},
}

var crewServiceStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the installed service",
	Long: `Start the installed service, also after "crew service stop".

With --at-boot it is for a machine's own startup: it leaves a stopped service
stopped and does nothing, and says nothing, where none is installed.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		if err := s.Start(cmd.Context(), serviceAtBoot); err != nil {
			return err
		}
		if !serviceAtBoot {
			_, _ = ui.Fprintf(cmd.OutOrStdout(), "The service runs. See how it does with: weside crew service status\n")
		}
		return nil
	},
}

var crewServiceUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Stop the service and remove it from this machine",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		note, err := s.Uninstall()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		_, _ = ui.Fprintf(out, `Removed: the service, its registration, its state and its log.
%s
Your weside sign-in, this machine's id and the crew's local files stay here, and what is in weside stays there.
To sign out: weside auth logout
`, detachedNote)
		if note != "" {
			_, _ = ui.Fprintf(out, "%s\n", note)
		}
		return nil
	},
}

var crewServiceStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show whether the service runs and weside takes what it sends",
	Long: `Show whether the service runs and weside takes what it sends, and for each fault what
to do. Exits 0 only when both hold, else 1. --json prints an object in every case.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		st := s.Status(cmd.Context())
		if IsJSON() {
			ui.PrintJSON(st)
		} else {
			printServiceStatus(cmd.OutOrStdout(), st)
		}
		if !st.OK {
			return errors.New("the crew's board is not kept up to date")
		}
		return nil
	},
}

var serviceWords = map[string]string{
	service.Running: "runs", service.Stopped: "stopped by you", service.NotRunning: "does not run", service.NotInstalled: "not installed",
}

func printServiceStatus(out io.Writer, st *service.Status) {
	say := func(format string, args ...any) { _, _ = ui.Fprintf(out, format+"\n", args...) }
	say("Service: %s", serviceWords[st.Service])
	if st.Begins != nil {
		say("%s", st.Begins.Text)
	}
	if st.VersionInstalled != "" || st.VersionRunning != "" {
		say("Version: %s running, %s installed", orDash(st.VersionRunning), orDash(st.VersionInstalled))
	}
	for _, c := range st.Crews {
		say("\nCrew: %s\n  State directory: %s\n  Sends to: %s", c.Folder, c.StateDir, c.APIURL)
		for _, one := range c.Circles {
			sent := "never"
			if one.SentAt != nil {
				sent = one.SentAt.UTC().Format("2006-01-02 15:04:05 UTC")
			}
			say("  Circle %d: document %d s old, last sent %s", one.Circle, one.AgeSeconds, sent)
		}
	}
	if len(st.Faults)+len(st.Warnings) > 0 {
		say("")
	}
	for _, f := range st.Faults {
		say("! %s", f.Text)
	}
	for _, f := range st.Warnings {
		say("- %s", f.Text)
	}
}

var crewServiceLogCmd = &cobra.Command{
	Use:   "log",
	Short: "Print what the service and its programs said",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		data, err := s.Log()
		if err != nil {
			return err
		}
		_, err = safeWriter{cmd.OutOrStdout()}.Write(data)
		return err
	},
}

var crewServiceRunCmd = &cobra.Command{
	Use:   "run",
	Short: "Run the installed service in the foreground",
	Long: `Run the installed service in the foreground until it is ended. The system calls this;
by hand it shows what happens. There is only one at a time.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := crewService()
		if err != nil {
			return err
		}
		var echo io.Writer
		if term.IsTerminal(os.Stderr.Fd()) {
			echo = safeWriter{cmd.ErrOrStderr()}
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		why, err := s.Run(ctx, echo)
		if why != "" {
			_, _ = ui.Fprintf(cmd.ErrOrStderr(), "%s\n", why)
		}
		return err
	},
}

func init() {
	flags := crewServiceInstallCmd.Flags()
	flags.StringVar(&serviceCrewDir, "crew-dir", "", "the main checkout of the crew's repo")
	flags.StringVar(&crewStateDir, "state-dir", "", "the crew's state directory")
	flags.StringArrayVar(&serviceKeepEnv, "keep-env", nil, "a variable of this shell the programs get too (repeatable)")
	crewServiceStartCmd.Flags().BoolVar(&serviceAtBoot, "at-boot", false, "for the machine's startup: respect an earlier stop, be silent without a service")
	crewServiceCmd.AddCommand(crewServiceInstallCmd, crewServiceUninstallCmd, crewServiceStartCmd, crewServiceStopCmd,
		crewServiceStatusCmd, crewServiceLogCmd, crewServiceRunCmd)
	crewCmd.AddCommand(crewServiceCmd)
}
