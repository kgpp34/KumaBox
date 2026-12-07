package sandbox

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kumabox/kumabox/internal/client"
	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/types"
)

// commandExitError propagates a guest command's status without printing an
// extra KumaBox diagnostic after the guest has already written its output.
type commandExitError struct {
	code int
}

func (e *commandExitError) Error() string {
	return fmt.Sprintf("guest command exited with status %d", e.code)
}
func (e *commandExitError) ExitCode() int { return e.code }
func (e *commandExitError) Silent() bool  { return true }

// NewExecCommand builds the streaming guest exec command.
func NewExecCommand(configuration configProvider) *cobra.Command {
	var environment []string
	var interactive bool
	var detach, asJSON, pty, keepStdin bool
	var cols, rows uint16
	var cwd, user string
	command := &cobra.Command{
		Use:   "exec [flags] SANDBOX -- COMMAND [ARGS...]",
		Short: "run a command inside a running sandbox",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(command *cobra.Command, args []string) (returnErr error) {
			if detach && interactive {
				return invalidFlag("detach", errors.New("cannot be combined with --interactive; use --stdin or --pty with --detach"))
			}
			if asJSON && !detach {
				return invalidFlag("json", errors.New("requires --detach"))
			}
			if (pty || keepStdin || cols != 0 || rows != 0) && !detach {
				return invalidFlag("pty", errors.New("--pty, --stdin, --cols and --rows require --detach"))
			}
			environmentMap, err := parseEnvironment(environment)
			if err != nil {
				return invalidFlag("env", err)
			}
			invocation := types.Command{
				Args: append([]string(nil), args[1:]...), Env: environmentMap, Cwd: cwd, User: user,
				PTY: pty, Cols: cols, Rows: rows, Stdin: keepStdin,
			}
			if err := invocation.Validate(); err != nil {
				return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
			}
			service, err := client.OpenSandbox(command.Context(), configuration(), nil)
			if err != nil {
				return err
			}
			defer func() {
				returnErr = errors.Join(returnErr, errdefs.WithContext(service.Close(), errdefs.ContextInfo{
					Operation: "execute sandbox command",
					Entity:    args[0],
					Phase:     "close client",
					Action:    "retry the command",
				}))
			}()
			if detach {
				process, err := service.Spawn(command.Context(), args[0], invocation)
				if err != nil {
					return err
				}
				if asJSON {
					return writeGuestJSON(command.OutOrStdout(), process)
				}
				_, err = fmt.Fprintln(command.OutOrStdout(), process.ID)
				return err
			}
			var input io.Reader
			if interactive {
				ownedInput, inputErr := fileInput(command, "-")
				if inputErr != nil {
					return inputErr
				}
				defer func() { _ = ownedInput.Close() }()
				input = ownedInput
			}
			exitCode, err := service.Exec(command.Context(), args[0], invocation, input, command.OutOrStdout(), command.ErrOrStderr())
			if err != nil {
				return err
			}
			if exitCode != 0 {
				return &commandExitError{code: exitCode}
			}
			return nil
		},
	}
	command.Flags().StringArrayVarP(&environment, "env", "e", nil, "set a guest environment variable in KEY=VALUE form (repeatable)")
	command.Flags().BoolVarP(&interactive, "interactive", "i", false, "attach stdin to the guest command")
	command.Flags().StringVar(&cwd, "cwd", "", "absolute guest working directory")
	command.Flags().StringVarP(&user, "user", "u", "", "existing guest username or numeric UID")
	command.Flags().BoolVarP(&detach, "detach", "d", false, "start an agent-owned background command and print its process ID")
	command.Flags().BoolVar(&pty, "pty", false, "allocate a Linux PTY for the background command (requires --detach)")
	command.Flags().Uint16Var(&cols, "cols", 0, "initial PTY width in columns (requires --detach --pty)")
	command.Flags().Uint16Var(&rows, "rows", 0, "initial PTY height in rows (requires --detach --pty)")
	command.Flags().BoolVar(&keepStdin, "stdin", false, "keep stdin open for process stdin writes (requires --detach)")
	command.Flags().BoolVar(&asJSON, "json", false, "print background process information as JSON (requires --detach)")
	return command
}

// parseEnvironment converts repeatable CLI values at the presentation
// boundary. Later occurrences replace earlier ones, matching common CLI flag
// behavior without leaking KEY=VALUE syntax into core or the guest client.
func parseEnvironment(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	environment := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("%q must be KEY=VALUE", entry)
		}
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, fmt.Errorf("%q must not contain NUL bytes", entry)
		}
		environment[key] = value
	}
	return environment, nil
}
