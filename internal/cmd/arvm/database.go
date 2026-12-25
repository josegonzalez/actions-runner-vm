package arvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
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

Run it as the user that runs the server, or as root.`,
	Args: cobra.ExactArgs(1),
	RunE: runDatabaseBackup,
}

var databaseRestoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "Replace the database by a backup",
	Long: `Replace the database by a backup, after a question. Stop the server first.

The current database is kept as a file next to it, whose name has
"before-restore" and the time. If the command fails, the current database stays
in place.

API tokens are those of the backup afterwards: a token that was revoked since
then works again. arvm does not know runners that are newer than the backup, so
the command lists them.

Run it as the user that runs the server, or as root.`,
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

// joinLine joins errors on one line.
func joinLine(a, b error) error {
	if a == nil || b == nil {
		return errors.Join(a, b)
	}
	return fmt.Errorf("%w; %w", a, b)
}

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

func backUpDatabase(cmd *cobra.Command, target string) (err error) {
	// Only the database path is used, so the configuration is not validated.
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// The errors from here on are not about how the command is used
	cmd.SilenceUsage = true

	file, err := store.DatabaseFile(cfg.Database.Path)
	if err != nil {
		return err
	}
	if _, err := os.Stat(file); err != nil {
		return fmt.Errorf("there is no database to back up: %w", err)
	}
	// Reading it can still create -wal and -shm files.
	files, err := databaseOwnership.prepare(file)
	if err != nil {
		return err
	}
	defer func() {
		err = joinLine(err, files.finish())
	}()
	staged, err := databaseOwnership.untrusted(filepath.Dir(target))
	if err != nil {
		return err
	}

	ctx, stop := databaseContext()
	defer stop()
	contents, size, err := store.Backup(ctx, file, target, staged)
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

func restoreDatabase(cmd *cobra.Command, backup string) (err error) {
	cfg, _, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	cmd.SilenceUsage = true
	if !databaseRestoreYes && !hasTerminal() {
		return errors.New("nothing was changed, since there is no terminal to confirm it: use --yes to restore without a question")
	}

	file, err := store.DatabaseFile(cfg.Database.Path)
	if err != nil {
		return err
	}
	if databaseOwnership.geteuid() != 0 {
		if err := cfg.CreateDataDir(); err != nil {
			return err
		}
	}
	files, err := databaseOwnership.prepare(file)
	if err != nil {
		return err
	}
	if err := databaseOwnership.checkLink(cfg.Database.Path, files); err != nil {
		return err
	}
	own, err := databaseOwnership.restoredOwner(file, files)
	if err != nil {
		return err
	}
	staged, err := databaseOwnership.untrusted(filepath.Dir(file))
	if err != nil {
		return err
	}
	defer func() {
		err = joinLine(err, files.finish())
	}()

	lock, err := store.Lock(file, logging.NewWithOutput("error", io.Discard))
	if errors.Is(err, store.ErrLocked) {
		return fmt.Errorf("%w. Stop the server first", err)
	}
	if err != nil {
		return err
	}
	defer lock.Release()
	if !lock.Held() {
		return fmt.Errorf("the file system does not support locks, so arvm cannot check that no server uses %s", file)
	}

	ctx, stop := databaseContext()
	defer stop()
	out := cmd.OutOrStdout()
	var contents *store.Contents
	confirmed := false
	result, err := store.Restore(ctx, file, lock, backup, store.RestoreOptions{
		Staged: staged,
		Own:    own,
		Confirm: func(c *store.Contents, lost store.LostRunners) (bool, error) {
			contents = c
			if err := printRestore(out, backup, c, lost); err != nil {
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

	// These stay after an error too
	if result.Copy != "" {
		fmt.Fprintf(out, "\nThe previous database was copied to %s\n", cleanText(result.Copy))
	}
	if result.Restored && len(result.Moved) > 0 {
		fmt.Fprintln(out, "\nThe previous database was damaged or missing. What was left of it is now at:")
		for _, path := range result.Moved {
			fmt.Fprintf(out, "  %s\n", cleanText(path))
		}
	}
	if result.Restored {
		fmt.Fprintf(out, "Restored %s\n", cleanText(file))
		fmt.Fprintf(out, "\nTokens are those of the backup (valid: %d). Tokens that were revoked since then work again, so check them with arvm token list.\n", contents.ValidTokens)
	}
	switch {
	case result.Restored && err != nil:
		return err
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return errors.New("canceled, so the database was not replaced")
	case err != nil:
		return fmt.Errorf("the database was not replaced: %w", err)
	case !confirmed:
		fmt.Fprintln(out, "Nothing was changed")
	}
	return nil
}

// printRestore shows what a restore would bring back, and what it would lose.
func printRestore(out io.Writer, backup string, c *store.Contents, lost store.LostRunners) error {
	fmt.Fprintf(out, "Backup: %s\n", cleanText(backup))
	if c.Newest.IsZero() {
		fmt.Fprintln(out, "The backup is empty: it has no runners, jobs, tokens or events")
	} else {
		fmt.Fprintf(out, "Newest entry: %s\n", c.Newest.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "Runners: %d\n", c.Runners)
	fmt.Fprintf(out, "Jobs: %d\n", c.Jobs)
	fmt.Fprintf(out, "Tokens: %d, %d of them valid\n", c.Tokens, c.ValidTokens)

	if lost.Unreadable != nil {
		fmt.Fprintf(out, "\nThe current database cannot be read, so look for runners that are newer than the backup on the backends: %s\n", printable(lost.Unreadable.Error()))
	}
	if len(lost.Runners) == 0 {
		return nil
	}
	fmt.Fprintln(out, "\narvm will not know these runners, which are not in the backup. Delete their instances on the backend yourself:")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  NAME\tBACKEND")
	for _, r := range lost.Runners {
		fmt.Fprintf(w, "  %s\t%s\n", printable(r.Name), printable(r.BackendType))
	}
	return w.Flush()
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

// untrusted reports whether the command runs as root and another user can change
// a directory, and so replace files while they are written.
func (o dbOwnership) untrusted(dir string) (bool, error) {
	if o.geteuid() != 0 {
		return false, nil
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	uid, _, ok := o.owner(dir, fi)
	shared := fi.Mode().Perm()&0o022 != 0 && fi.Mode()&fs.ModeSticky == 0
	return !ok || uid != 0 || shared, nil
}

// checkLink returns an error if the command runs as root, and the database path
// is a link that a user could have made to a directory of someone else. files
// is for the file that the link leads to.
func (o dbOwnership) checkLink(path string, files *dbFiles) error {
	link, err := o.prepare(path)
	if err != nil || link == nil {
		return err
	}
	if files == nil || files.uid != link.uid {
		return fmt.Errorf("%s is a symbolic link of user %d to a directory of another user, so set database.path to the file itself", path, link.uid)
	}
	return nil
}

// restoredOwner returns what gives a new file next to the database to the user
// that runs the server, or nil if that is the user of this command. That user
// owns the directory, or else the current database.
func (o dbOwnership) restoredOwner(file string, files *dbFiles) (func(f *os.File) error, error) {
	give := func(uid, gid int) func(f *os.File) error {
		return func(f *os.File) error {
			if err := o.fchown(f, uid, gid); err != nil {
				return fmt.Errorf("failed to give %s to user %d: %w", f.Name(), uid, err)
			}
			return nil
		}
	}
	if files != nil {
		return give(files.uid, files.gid), nil
	}
	fi, err := os.Lstat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	uid, gid, ok := o.owner(file, fi)
	euid := o.geteuid()
	switch {
	case !ok || uid == euid:
		return nil, nil
	case euid == 0:
		return give(uid, gid), nil
	default:
		// The server could not write to a file of this user
		return nil, fmt.Errorf("%s belongs to user %d, so run this command as that user or as root", file, uid)
	}
}
