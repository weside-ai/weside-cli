package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/weside-ai/weside-cli/internal/api"
	"github.com/weside-ai/weside-cli/internal/auth"
	"github.com/weside-ai/weside-cli/internal/config"
	"github.com/weside-ai/weside-cli/internal/crew"
	"github.com/weside-ai/weside-cli/internal/ui"
)

var (
	crewStateDir string
	crewAccount  string
	crewMoveYes  bool
)

var crewCmd = &cobra.Command{
	Use:   "crew",
	Short: "Show a crew of coding agents on the board of a weside circle",
	Long: `Show a crew of coding agents on the board of a weside circle you created.

The ` + "`we`" + ` plugin for Claude Code writes one local document per circle about the
crew's sessions on this machine. "crew serve" carries it to weside and brings the
board back. Nothing is sent unless a repo names a circle and that document exists.`,
}

var crewServeCmd = &cobra.Command{
	Use:   "serve <circle-id>",
	Short: "Carry the crew's local document to weside and bring the board back",
	Long: `Carry the crew's local document to the board of a circle, and the board and its
entries back into local files. Runs until it is stopped, the CLI is updated or the
API URL is changed.

What is sent: the crew's sessions (name, role, state, what they say they do), work
items, change requests, open ends, questions to you, the members' own state texts,
and when each of these was last read. The plugin decides what stands in the
document; weside takes only the fields it knows. Not sent: transcripts, paths, host
names, logs, tokens.

What comes back: the board as weside has it, and entries such as your answers.

Nothing is sent without a circle: the circle's number is an argument, and there has
to be a document for it in the state directory (--state-dir, WE_STATE_DIR, default
~/.claude/we-state).`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		circle, err := parseCircleID(args[0])
		if err != nil {
			return err
		}
		if err := requireSafeTransport(GetAPIURL()); err != nil {
			return err
		}
		opts, err := crewOptions(circle, func(line string) {
			_, _ = ui.Fprintf(cmd.ErrOrStderr(), "%s crew %d: %s\n", time.Now().UTC().Format(time.RFC3339), circle, line)
		})
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return crew.Run(ctx, opts)
	},
}

// requireSafeTransport keeps an unattended process from sending the login in the
// clear because of a typo in the address.
func requireSafeTransport(apiURL string) error {
	u, err := url.Parse(apiURL)
	if err == nil && (u.Scheme == "https" || u.Scheme == "http" && auth.Environment(apiURL) == "dev") {
		return nil
	}
	return errors.New("refusing to send your login in the clear: the API URL has to start with https:// (http:// only for localhost)")
}

func crewOptions(circle int, log func(string)) (*crew.Options, error) {
	stateDir := crewStateDir
	if stateDir == "" {
		dir, err := crew.StateDir()
		if err != nil {
			return nil, err
		}
		stateDir = dir
	}
	idFile, err := crew.IDPath()
	if err != nil {
		return nil, err
	}
	configDir, err := config.EnsureConfigDir()
	if err != nil {
		return nil, err
	}
	configFile := viper.ConfigFileUsed()
	if configFile == "" {
		configFile = filepath.Join(configDir, "config.yaml")
	}
	apiURL := GetAPIURL()
	return &crew.Options{
		Circle:   circle,
		StateDir: stateDir,
		IDFile:   idFile,
		Connect:  newAuthenticatedClientV2,
		Renew: func(rejected string) error {
			_, err := auth.RenewToken(rejected)
			return err
		},
		SignedIn:   auth.SignedInAccount,
		Account:    crewAccount,
		LoginFile:  auth.NewStorage(apiURL).FilePath(),
		ConfigFile: configFile,
		Reload: func() bool {
			return viper.ReadInConfig() == nil && GetAPIURL() != apiURL
		},
		Binary: ownProgram(),
		Log:    log,
	}, nil
}

// ownProgram is the path this program was started by, not the file behind it: a
// package manager updates by pointing the path at another file.
func ownProgram() string {
	if path, err := exec.LookPath(os.Args[0]); err == nil {
		if abs, err := filepath.Abs(path); err == nil {
			return abs
		}
	}
	path, _ := os.Executable()
	return path
}

func parseCircleID(arg string) (int, error) {
	id, err := strconv.Atoi(arg)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("%q is no circle id; list yours with: weside circles list", arg)
	}
	return id, nil
}

func crewPath(circle int, rest string) string {
	return "/crew/" + strconv.Itoa(circle) + rest
}

// crewError puts the two refusals a person can meet in words.
func crewError(err error) error {
	switch {
	case api.HasType(err, "circle-not-found"):
		return errors.New("there is no such circle")
	case api.HasType(err, "crew-no-board"):
		return errors.New("this circle has no board yet; the first `weside crew serve` with a document opens it")
	}
	return err
}

var crewStateCmd = &cobra.Command{
	Use:   "state <circle-id>",
	Short: "Show a circle's crew board as weside has it",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		circle, err := parseCircleID(args[0])
		if err != nil {
			return err
		}
		client, err := newAuthenticatedClientV2()
		if err != nil {
			return err
		}
		var state map[string]any
		if err := client.Get(cmd.Context(), crewPath(circle, "/state"), &state); err != nil {
			return crewError(err)
		}
		if IsJSON() {
			ui.PrintJSON(state)
			return nil
		}
		printCrewState(state)
		return nil
	},
}

func printCrewState(state map[string]any) {
	board, _ := state["board"].(map[string]any)
	if board == nil {
		ui.Println("Nothing has been sent to this circle yet.")
		return
	}
	heard := "heard"
	if board["silent"] == true {
		heard = "silent, last heard"
	}
	ui.Printf("The crew's machine: %s %s\n\n", heard, orDash(strOf(board["heard_at"])))

	sources, _ := state["sources"].(map[string]any)
	names := make([]string, 0, len(sources))
	for name := range sources {
		names = append(names, name)
	}
	slices.Sort(names)
	rows := make([][]string, 0, len(names))
	for _, name := range names {
		source, _ := sources[name].(map[string]any)
		read := "yes"
		if source["read"] != true {
			read = "no: " + orDash(strOf(source["gap"]))
		}
		rows = append(rows, []string{name, read, orDash(strOf(source["collected_at"]))})
	}
	ui.PrintTable([]string{"SOURCE", "READ", "COLLECTED"}, rows)

	rows = nil
	counts := map[string]int{}
	for _, raw := range asSlice(state["items"]) {
		item, _ := raw.(map[string]any)
		kind := strOf(item["kind"])
		if kind != "session" {
			counts[kind]++
			continue
		}
		facts, _ := item["facts"].(map[string]any)
		text, _ := item["text"].(map[string]any)
		rows = append(rows, []string{
			orDash(strOf(facts["name"])), orDash(strOf(facts["role"])),
			orDash(strOf(facts["activity"])), truncate(strOf(text["doing"]), 60),
		})
	}
	fmt.Println()
	ui.PrintTable([]string{"SESSION", "ROLE", "ACTIVITY", "DOING"}, rows)
	kinds := make([]string, 0, len(counts))
	for kind, n := range counts {
		kinds = append(kinds, fmt.Sprintf("%d %s", n, kind))
	}
	slices.Sort(kinds)
	if len(kinds) > 0 {
		ui.Printf("\nAlso on the board: %s\n", strings.Join(kinds, ", "))
	}
}

func strOf(v any) string {
	s, _ := v.(string)
	return s
}

var crewMoveCmd = &cobra.Command{
	Use:   "move <circle-id>",
	Short: "Give a circle's crew board to this machine",
	Long: `Give a circle's crew board to this machine. A board takes data from one machine
only, and another one never takes over by itself. Run this where the board shall
live, for example on a new machine, or when this one lost its id.

The other machine is refused from then on. Run it again if the answer got lost: the
second time changes nothing.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		circle, err := parseCircleID(args[0])
		if err != nil {
			return err
		}
		return moveCrewBoard(cmd.Context(), cmd.ErrOrStderr(), circle)
	},
}

func moveCrewBoard(ctx context.Context, stderr io.Writer, circle int) error {
	client, err := newAuthenticatedClientV2()
	if err != nil {
		return err
	}
	var state map[string]any
	if err := client.Get(ctx, crewPath(circle, "/state"), &state); err != nil {
		return crewError(err)
	}
	board, _ := state["board"].(map[string]any)
	if board == nil {
		return crewError(&api.Error{Type: "crew-no-board"})
	}

	_, _ = ui.Fprintf(stderr, `The machine that has this board now was last heard at %s.
It will be refused from now on. Answers still on their way to it do not arrive. For
those it had already fetched, it stays unclear whether they took effect.
`, orDash(strOf(board["heard_at"])))
	if !crewMoveYes {
		if stdinReader == os.Stdin && !term.IsTerminal(os.Stdin.Fd()) {
			return errors.New("refusing to move the board without a question; confirm with --yes")
		}
		_, _ = fmt.Fprint(stderr, "Move the board to this machine? [y/N] ")
		line, _ := bufio.NewReader(stdinReader).ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			return errors.New("not moved")
		}
	}

	path, err := crew.IDPath()
	if err != nil {
		return err
	}
	id, err := crew.PrepareID(path)
	if err != nil {
		return err
	}
	var result map[string]any
	if err := client.Post(ctx, crewPath(circle, "/move"), map[string]string{"document_id": id}, &result); err != nil {
		var answer *api.Error
		if errors.As(err, &answer) && answer.StatusCode < http.StatusInternalServerError {
			return crewError(err)
		}
		return fmt.Errorf("%w — the board may have moved; running the same command again is safe", err)
	}
	// The carrier here waits for this file to be written anew.
	if err := crew.WriteID(path, id); err != nil {
		return fmt.Errorf("the board moved, but %w — running the same command again is safe", err)
	}
	if IsJSON() {
		ui.PrintJSON(result)
		return nil
	}
	ended, _ := result["ended"].(float64)
	ui.PrintSuccess("The board is on this machine now. Entries that ended with the move: %d", int(ended))
	return nil
}

func init() {
	crewServeCmd.Flags().StringVar(&crewStateDir, "state-dir", "", "the crew's state directory (default: WE_STATE_DIR, else ~/.claude/we-state)")
	crewServeCmd.Flags().StringVar(&crewAccount, "account", "", "send only while this account is signed in (its id: sub in weside auth token --decode)")
	crewMoveCmd.Flags().BoolVarP(&crewMoveYes, "yes", "y", false, "move without asking")
	crewCmd.AddCommand(crewServeCmd, crewStateCmd, crewMoveCmd)
	rootCmd.AddCommand(crewCmd)
}
