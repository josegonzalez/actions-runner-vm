package arvm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/josegonzalez/actions-runner-vm/internal/logging"
	"github.com/josegonzalez/actions-runner-vm/internal/store"
	"github.com/spf13/cobra"
)

var databaseCmd = &cobra.Command{
	Use:   "database",
	Short: "Back up and restore the database",
	Long:  `Commands for the database of the server, on its host.`,
}

var databaseBackupCmd = &cobra.Command{
	Use:   "backup <file>",
	Short: "Copy the database to a new file",
	Long: `Copy the database to a new file, which must not exist. The server may be
running. The file is complete and checked once it has its name.

The file has hashes of the API tokens and the logs of runners, so only its owner
can read it. The configuration and keys are not in it.

Run it as the user that runs the server. Root can only use it in directories that
no other user can change.`,
	Args: cobra.ExactArgs(1),
	RunE: runDatabaseBackup,
}

var databaseRestoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "Replace the database by a backup",
	Long: `Replace the database by a backup, after a question. Stop the server first.

The current database is kept as a file next to it, whose name has
"before-restore" and the time. If the command fails, the current database stays
in place, unless the error says that the database was restored, or where the
files of the current database are now.

API tokens are those of the backup afterwards: a token that was revoked since
then works again. Check them before you start the server. arvm does not know
runners that are newer than the backup, so the command lists them.

Only restore backups that you made yourself, and that nobody else could change.

Run it as the user that runs the server. Root can only use it in directories that
no other user can change.`,
	Args: cobra.ExactArgs(1),
	RunE: runDatabaseRestore,
}

var databaseRestoreYes bool

func init() {
	rootCmd.AddCommand(databaseCmd)
	databaseCmd.AddCommand(databaseBackupCmd, databaseRestoreCmd)

	databaseRestoreCmd.Flags().BoolVarP(&databaseRestoreYes, "yes", "y", false, "restore without a question")
}

// databaseError is an error that can have text from a database. Its message is
// safe to print.
type databaseError struct{ err error }

func (e *databaseError) Error() string { return cleanText(e.err.Error()) }
func (e *databaseError) Unwrap() error { return e.err }

// databaseContext ends when the command is interrupted, so that it can clean up.
// Another signal ends it at once.
func databaseContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}

func runDatabaseBackup(cmd *cobra.Command, args []string) error {
	if err := backUpDatabase(cmd, args[0]); err != nil {
		return &databaseError{err}
	}
	return nil
}

func backUpDatabase(cmd *cobra.Command, target string) error {
	// Only the database path is used, so the configuration is not validated.
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true

	file, err := databaseOwnership.databaseFile(cmd, cfg.Database.Path)
	if err == nil {
		_, err = os.Stat(file)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("there is no database to back up: %w", err)
	}
	if err != nil {
		return err
	}
	resolved, err := databaseOwnership.backupFile(target)
	if err != nil {
		return err
	}

	ctx, stop := databaseContext()
	defer stop()
	contents, size, err := store.Backup(ctx, file, resolved)
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return errors.New("canceled, so there is no backup")
	}
	if err != nil {
		return fmt.Errorf("failed to back up the database: %w", err)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Backup: %s\n", target)
	fmt.Fprintf(out, "Size: %d bytes\n", size)
	fmt.Fprintf(out, "Runners: %d\n", contents.Runners)
	fmt.Fprintf(out, "Jobs: %d\n", contents.Jobs)
	fmt.Fprintf(out, "Tokens: %d\n", contents.Tokens)
	return nil
}

func runDatabaseRestore(cmd *cobra.Command, args []string) error {
	if err := restoreDatabase(cmd, args[0]); err != nil {
		return &databaseError{err}
	}
	return nil
}

func restoreDatabase(cmd *cobra.Command, backup string) error {
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	cmd.SilenceUsage = true
	if !databaseRestoreYes && !hasTerminal() {
		return errors.New("nothing was changed, since there is no terminal to confirm it: use --yes to restore without a question")
	}

	if databaseOwnership.geteuid() != 0 {
		if err := cfg.CreateDataDir(); err != nil {
			return err
		}
	}
	file, err := databaseOwnership.databaseFile(cmd, cfg.Database.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("create the directory of the database first, for the user that runs the server: %w", err)
	}
	if err != nil {
		return err
	}
	if err := databaseOwnership.checkOwner(file); err != nil {
		return err
	}

	lock, err := store.Lock(cfg.Database.Path, logging.NewWithOutput("error", io.Discard))
	if errors.Is(err, store.ErrLocked) {
		return fmt.Errorf("%w. Stop the server first", err)
	}
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }() // The end of the process releases it too
	if !lock.Held() {
		return fmt.Errorf("the file system does not support locks, so arvm cannot check that no server uses %s", file)
	}

	ctx, stop := databaseContext()
	defer stop()
	out := cmd.OutOrStdout()
	var contents *store.Contents
	confirmed := false
	// If out is a pipe that its reader closes, writing returns an error, instead of Go ending
	// the program without a message
	signal.Ignore(syscall.SIGPIPE)
	result, err := store.Restore(ctx, file, lock, backup, store.RestoreOptions{
		Confirm: func(c *store.Contents, changes store.Changes) (bool, error) {
			contents = c
			if err := printRestore(out, backup, c, changes); err != nil {
				return false, err
			}
			if !databaseRestoreYes {
				question := fmt.Sprintf("Replace %s by this backup?", cleanText(file))
				if !confirm(interruptibleReader{ctx, cmd.InOrStdin()}, out, question) {
					return false, ctx.Err()
				}
			}
			confirmed = true
			return true, nil
		},
	})

	switch {
	case result.Restored && err != nil:
		err = fmt.Errorf("the database was restored, but %w", err)
	case result.Restored:
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		err = errors.New("canceled, so the database was not replaced")
	case err != nil:
		err = fmt.Errorf("the database was not replaced: %w", err)
	}
	text := restoreText(file, result, contents)
	if err == nil && !confirmed {
		text += "Nothing was changed\n"
	}
	if text == "" {
		return err
	}
	if _, writeErr := io.WriteString(out, text); writeErr != nil {
		switch {
		case err != nil:
			err = fmt.Errorf("%w. Not all messages about it could be written: %w", err, writeErr)
		case result.Restored:
			err = fmt.Errorf("the database was restored, but not all messages about it could be written: %w", writeErr)
		default:
			err = fmt.Errorf("the database was not replaced, but that could not be written: %w", writeErr)
		}
	}
	return err
}

// restoreText says what a restore has changed, also if it failed.
func restoreText(file string, result store.RestoreResult, contents *store.Contents) string {
	var text strings.Builder
	if result.Copy != "" {
		fmt.Fprintf(&text, "\nThe previous database was copied to %s\n", cleanText(result.Copy))
		if result.CopyRefused != nil {
			fmt.Fprintf(&text, "It cannot be restored as it is: %s\n", cleanText(result.CopyRefused.Error()))
		}
	}
	if result.Restored && len(result.Moved) > 0 {
		fmt.Fprintln(&text, "\nThe previous database was damaged or missing. What was left of it is now at:")
		for _, path := range result.Moved {
			fmt.Fprintf(&text, "  %s\n", cleanText(path))
		}
	}
	if result.Restored {
		fmt.Fprintf(&text, "Restored %s\n", cleanText(file))
		fmt.Fprintf(&text, "\nTokens are those of the backup (valid: %d). Tokens that were revoked since then work again, so check them with arvm token list before you start the server.\n", contents.ValidTokens)
	}
	return text.String()
}

func poolNames(pools []string) string {
	if len(pools) == 0 {
		return "none"
	}
	names := make([]string, len(pools))
	for i, name := range pools {
		names[i] = printable(name)
	}
	return strings.Join(names, ", ")
}

// printRestore shows what a restore would bring back, and what it would lose. Nobody may
// miss that, so it returns an error if it cannot be written.
func printRestore(w io.Writer, backup string, c *store.Contents, changes store.Changes) error {
	out := &bytes.Buffer{}
	describeRestore(out, backup, c, changes)
	if _, err := w.Write(out.Bytes()); err != nil {
		return fmt.Errorf("failed to write what the restore changes: %w", err)
	}
	return nil
}

func describeRestore(out *bytes.Buffer, backup string, c *store.Contents, changes store.Changes) {
	fmt.Fprintf(out, "Backup: %s\n", cleanText(backup))
	if c.Newest.IsZero() {
		fmt.Fprintln(out, "The backup is empty: it has no runners, jobs, tokens or events")
	} else {
		fmt.Fprintf(out, "Newest entry: %s\n", c.Newest.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "Runners: %d\n", c.Runners)
	fmt.Fprintf(out, "Jobs: %d\n", c.Jobs)
	fmt.Fprintf(out, "Tokens: %d, %d of them valid\n", c.Tokens, c.ValidTokens)
	if c.Paused {
		fmt.Fprintln(out, "Paused: yes, so arvm creates no runners until you run arvmctl resume")
	} else {
		fmt.Fprintln(out, "Paused: no")
	}
	fmt.Fprintf(out, "Pools disabled by a command: %s\n", poolNames(c.DisabledPools))
	fmt.Fprintf(out, "Pools enabled by a command, also if the configuration disables them: %s\n", poolNames(c.EnabledPools))

	if changes.Unreadable != nil {
		fmt.Fprintln(out, "\nTokens that were revoked since the backup work again. Their number is unknown")
		if errors.Is(changes.Unreadable, store.ErrUnfinished) {
			fmt.Fprintln(out, "\nThe current database has an unfinished change, so arvm cannot compare it with the backup. After the restore, look for runners that are newer than the backup with \"arvm instance prune\"")
			return
		}
		fmt.Fprintf(out, "\nThe current database cannot be read, so look for runners that are newer than the backup with \"arvm instance prune\" after the restore: %s\n", printable(changes.Unreadable.Error()))
		return
	}
	fmt.Fprintf(out, "\nTokens that were revoked since the backup work again: %d\n", changes.RevokedTokens)
	describeRunners(out, "arvm will not know these runners or their instances. After the restore, \"arvm instance prune\" lists the instances and deletes those that are certainly from this server. Delete the others by name or on the backend yourself:", changes.Unknown)
	describeRunners(out, "These runners were not set up yet in the backup, so arvm deletes them when it starts, even if they have a job:", changes.Interrupted)
}

func describeRunners(out *bytes.Buffer, title string, runners []*store.Runner) {
	if len(runners) == 0 {
		return
	}
	fmt.Fprintf(out, "\n%s\n", title)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  NAME\tBACKEND")
	for _, r := range runners {
		fmt.Fprintf(w, "  %s\t%s\n", printable(r.Name), printable(r.BackendType))
	}
	_ = w.Flush() // A buffer takes everything
}

// interruptibleReader stops waiting for input when its context ends.
type interruptibleReader struct {
	ctx context.Context
	in  io.Reader
}

func (r interruptibleReader) Read(p []byte) (int, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data := make([]byte, len(p))
		n, err := r.in.Read(data)
		done <- result{data[:n], err}
	}()
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case got := <-done:
		return copy(p, got.data), got.err
	}
}

// pathMode returns the permissions of a file. Tests replace it.
var pathMode = func(_ string, info fs.FileInfo) fs.FileMode { return info.Mode().Perm() }

// foreignError means that another user can change a file or directory that root
// would use.
type foreignError struct {
	path string
	uid  int // The owner, which is 0 if others can write to it
}

func (e *foreignError) Error() string {
	if e.uid == 0 {
		return e.path + " can be changed by other users"
	}
	return fmt.Sprintf("%s belongs to %s", e.path, userName(e.uid))
}

// lookupUser finds a user by ID. Tests replace it.
var lookupUser = user.LookupId

// userName returns the name of a user, as sudo -u accepts it in a shell.
func userName(uid int) string {
	id := strconv.Itoa(uid)
	if u, err := lookupUser(id); err == nil {
		return shellQuote(u.Username)
	}
	return shellQuote("#" + id)
}

// shellQuote quotes a text for a POSIX shell, if it needs that.
func shellQuote(s string) string {
	if regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// rootOnly returns a foreignError if a user other than root can change a file. A
// directory such as /tmp counts too, although it has the sticky bit.
func (o dbOwnership) rootOnly(path string, info fs.FileInfo) error {
	uid, _, ok := o.owner(path, info)
	if !ok {
		return fmt.Errorf("failed to find the owner of %s", path)
	}
	if uid != 0 || pathMode(path, info)&0o022 != 0 {
		return &foreignError{path, uid}
	}
	return nil
}

// databaseFile returns the file of a database without links. For root, it returns
// an error if another user can change the file or something on the way to it, since
// that could also happen while the command runs.
func (o dbOwnership) databaseFile(cmd *cobra.Command, path string) (string, error) {
	if o.geteuid() != 0 {
		return store.DatabaseFile(path, nil)
	}
	file, err := store.DatabaseFile(path, o.rootOnly)
	if err == nil {
		for _, suffix := range databaseFileSuffixes[1:] {
			info, statErr := os.Lstat(file + suffix)
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			if err = statErr; err == nil {
				err = o.rootOnly(file+suffix, info)
			}
			if err != nil {
				break
			}
		}
	}
	var foreign *foreignError
	if !errors.As(err, &foreign) {
		return file, err
	}

	const refused = "root does not use a database that another user can change, and %w. "
	if o.ownsDatabase(foreign, path) {
		return "", fmt.Errorf(refused+"Run this as the user of the server, with the same arguments: sudo -u %s %s", foreign, userName(foreign.uid), cmd.CommandPath())
	}
	return "", fmt.Errorf(refused+"If the server runs as root, make sure that only root can change %s. Otherwise, run this command as the user of the server", foreign, foreign.path)
}

// ownsDatabase reports whether the owner of what was refused also owns the database
// and its directory, so that it is likely the user of the server.
func (o dbOwnership) ownsDatabase(refused *foreignError, path string) bool {
	if refused.uid == 0 {
		return false
	}
	file, err := store.DatabaseFile(path, nil)
	if err != nil {
		return false
	}
	for _, path := range []string{filepath.Dir(file), file} {
		info, err := os.Lstat(path)
		if err != nil {
			return false
		}
		if uid, _, ok := o.owner(path, info); !ok || uid != refused.uid {
			return false
		}
	}
	return true
}

// backupFile returns the path of a new backup. For root, it has no links, and it is
// an error if another user can change its directory or one above it.
func (o dbOwnership) backupFile(path string) (string, error) {
	if o.geteuid() != 0 {
		return path, nil
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	dir, err := store.ResolvePath(filepath.Dir(path), o.rootOnly)
	var foreign *foreignError
	if errors.As(err, &foreign) {
		return "", fmt.Errorf("root only writes a backup to a directory that no other user can change, and %w. Choose another directory", foreign)
	}
	return filepath.Join(dir, filepath.Base(path)), err
}

// checkOwner returns an error if the server could not write to a database that this
// user creates, since the current one belongs to another user.
func (o dbOwnership) checkOwner(file string) error {
	info, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if uid, _, ok := o.owner(file, info); ok && uid != o.geteuid() {
		return fmt.Errorf("%s belongs to %s, so run this command as that user", file, userName(uid))
	}
	return nil
}
