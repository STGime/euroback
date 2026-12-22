package cli

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// PlatformMigrationsCmd returns the PLATFORM migrations command — runs
// the platform's own migrations/ directory against a local/dev database.
// This is a platform-development tool, not a tenant capability; it lives
// under `eurobase admin migrations` so the user-facing `eurobase
// migrations` name serves tenant migrations (#190, TenantMigrationsCmd).
func PlatformMigrationsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrations",
		Short: "Platform migrations against a local/dev database (platform development only)",
	}
	cmd.AddCommand(migrationsCreateCmd())
	cmd.AddCommand(migrationsUpCmd())
	cmd.AddCommand(migrationsDownCmd())
	cmd.AddCommand(migrationsStatusCmd())
	return cmd
}

func migrationsCreateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new migration file pair",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.ReplaceAll(strings.ToLower(args[0]), " ", "_")
			dir := "migrations"

			if err := os.MkdirAll(dir, 0755); err != nil {
				return fmt.Errorf("creating migrations dir: %w", err)
			}

			// Determine next sequence number
			entries, _ := os.ReadDir(dir)
			maxSeq := 0
			for _, e := range entries {
				if len(e.Name()) >= 6 {
					var seq int
					if _, err := fmt.Sscanf(e.Name(), "%06d", &seq); err == nil && seq > maxSeq {
						maxSeq = seq
					}
				}
			}
			seq := maxSeq + 1

			upFile := filepath.Join(dir, fmt.Sprintf("%06d_%s.up.sql", seq, name))
			downFile := filepath.Join(dir, fmt.Sprintf("%06d_%s.down.sql", seq, name))

			ts := time.Now().Format("2006-01-02 15:04:05")
			upContent := fmt.Sprintf("-- Migration: %s\n-- Created: %s\n\n", name, ts)
			downContent := fmt.Sprintf("-- Rollback: %s\n-- Created: %s\n\n", name, ts)

			if err := os.WriteFile(upFile, []byte(upContent), 0644); err != nil {
				return fmt.Errorf("writing up migration: %w", err)
			}
			if err := os.WriteFile(downFile, []byte(downContent), 0644); err != nil {
				return fmt.Errorf("writing down migration: %w", err)
			}

			PrintSuccess(fmt.Sprintf("Created migration #%d: %s", seq, name))
			fmt.Printf("  %s\n", upFile)
			fmt.Printf("  %s\n", downFile)
			return nil
		},
	}
}

func migrationsUpCmd() *cobra.Command {
	var dryRun bool
	var dbURL string
	cmd := &cobra.Command{
		Use:   "up [N]",
		Short: "Run pending platform migrations against a local/dev database",
		Long: `Run pending migrations against the database pointed to by --database or
$DATABASE_URL. The CLI does NOT fetch a connection string from the gateway —
platform migrations are a deploy/development concern and must be run with a
credential you already hold (local dev DB, or the migrator role in CI/CD).

To change the structure of your own tenant's tables, use the console schema
editor or the /v1/db DDL endpoints; you do not need DATABASE_URL for that.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			connStr := dbURL
			if connStr == "" {
				connStr = os.Getenv("DATABASE_URL")
			}
			if connStr == "" {
				PrintError("DATABASE_URL is not set and --database was not provided.")
				fmt.Println("Platform migrations are run by the deploy pipeline or against a local dev DB.")
				fmt.Println("Set DATABASE_URL in your shell or pass --database <url>.")
				return fmt.Errorf("missing database url")
			}

			target, err := newMigrateTarget(connStr)
			if err != nil {
				return err
			}
			warnPasswordFlag(dbURL, target)
			tail := []string{"up"}
			if len(args) > 0 {
				tail = append(tail, args[0])
			}
			migrateArgs := target.args(tail...)

			if dryRun {
				fmt.Println("Run the following command:")
				target.printCommand(tail...)
				return nil
			}

			migrateBin, err := exec.LookPath("migrate")
			if err != nil {
				PrintWarning("'migrate' CLI not found in PATH. Install it:")
				fmt.Println("  brew install golang-migrate")
				fmt.Println("\nOr run manually:")
				target.printCommand(tail...)
				return nil
			}

			c := exec.Command(migrateBin, migrateArgs...)
			c.Env = target.env()
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			if err := c.Run(); err != nil {
				return fmt.Errorf("migrate failed: %w", err)
			}
			PrintSuccess("Migrations applied successfully")
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the command instead of running it")
	cmd.Flags().StringVar(&dbURL, "database", "", "Database URL (overrides $DATABASE_URL; prefer $DATABASE_URL when the URL has a password: command arguments are visible to other users of the machine)")
	return cmd
}

func migrationsDownCmd() *cobra.Command {
	var dryRun bool
	var dbURL string
	cmd := &cobra.Command{
		Use:   "down [N]",
		Short: "Roll back platform migrations against a local/dev database",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			connStr := dbURL
			if connStr == "" {
				connStr = os.Getenv("DATABASE_URL")
			}
			if connStr == "" {
				PrintError("DATABASE_URL is not set and --database was not provided.")
				fmt.Println("Set DATABASE_URL in your shell or pass --database <url>.")
				return fmt.Errorf("missing database url")
			}

			steps := "1"
			if len(args) > 0 {
				steps = args[0]
			}
			target, err := newMigrateTarget(connStr)
			if err != nil {
				return err
			}
			warnPasswordFlag(dbURL, target)
			tail := []string{"down", steps}
			migrateArgs := target.args(tail...)

			if dryRun {
				fmt.Println("Run the following command:")
				target.printCommand(tail...)
				return nil
			}

			migrateBin, err := exec.LookPath("migrate")
			if err != nil {
				PrintWarning("'migrate' CLI not found in PATH. Install it:")
				fmt.Println("  brew install golang-migrate")
				fmt.Println("\nOr run manually:")
				target.printCommand(tail...)
				return nil
			}

			c := exec.Command(migrateBin, migrateArgs...)
			c.Env = target.env()
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			if err := c.Run(); err != nil {
				return fmt.Errorf("migrate failed: %w", err)
			}
			PrintSuccess("Migration rolled back successfully")
			return nil
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print the command instead of running it")
	cmd.Flags().StringVar(&dbURL, "database", "", "Database URL (overrides $DATABASE_URL; prefer $DATABASE_URL when the URL has a password: command arguments are visible to other users of the machine)")
	return cmd
}

func migrationsStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "List local migration files",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "migrations"
			entries, err := os.ReadDir(dir)
			if err != nil {
				if os.IsNotExist(err) {
					PrintWarning("No migrations directory found. Run `eurobase migrations create <name>` to start.")
					return nil
				}
				return err
			}

			var files []string
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".up.sql") {
					files = append(files, e.Name())
				}
			}
			sort.Strings(files)

			if len(files) == 0 {
				PrintWarning("No migrations found.")
				return nil
			}

			headers := []string{"#", "Name", "File"}
			var rows [][]string
			for i, f := range files {
				name := strings.TrimSuffix(f, ".up.sql")
				rows = append(rows, []string{fmt.Sprintf("%d", i+1), name, f})
			}
			PrintTable(headers, rows)

			fmt.Printf("\n%d migration(s)\n", len(files))
			return nil
		},
	}
}

// migrateTarget is a database URL split for the migrate child process: the
// password goes into its environment (PGPASSWORD, read by the Postgres
// drivers), never into its arguments, which other users of the machine can
// read (ps, /proc/<pid>/cmdline).
type migrateTarget struct {
	url      string // URL without the password
	password string // "" when the URL has none
}

func newMigrateTarget(connStr string) (migrateTarget, error) {
	u, err := url.Parse(connStr)
	// No host is fine: migrate takes host=… in the query string, and a
	// Unix socket (postgres:///db?host=/var/run/postgresql).
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return migrateTarget{}, fmt.Errorf("the database setting must be a URL such as postgres://user:password@host:5432/db")
	}
	var t migrateTarget
	if u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			t.password = pw
			u.User = url.User(u.User.Username())
		}
	}
	q := u.Query()
	if pw := q.Get("password"); pw != "" {
		if t.password == "" {
			t.password = pw
		}
		q.Del("password")
		u.RawQuery = q.Encode()
	}
	t.url = u.String()
	return t, nil
}

func (t migrateTarget) args(tail ...string) []string {
	return append([]string{"-path", "./migrations", "-database", t.url}, tail...)
}

// display is the command to show the user: the password is not printed.
func (t migrateTarget) display(tail ...string) string {
	cmd := "migrate " + strings.Join(t.args(tail...), " ")
	if t.password != "" {
		cmd = "PGPASSWORD=*** " + cmd
	}
	return cmd
}

// printCommand prints the command for the user to run, and how to give it
// the password.
func (t migrateTarget) printCommand(tail ...string) {
	fmt.Printf("  %s\n", t.display(tail...))
	if t.password != "" {
		fmt.Println("  (set PGPASSWORD to the database password; it is not printed)")
	}
}

// warnPasswordFlag warns when the password came in through --database: it
// is then in this command's own arguments.
func warnPasswordFlag(flagValue string, t migrateTarget) {
	if flagValue != "" && t.password != "" {
		PrintWarning("--database has a password, so it is visible in this command's arguments to other users of the machine; prefer $DATABASE_URL.")
	}
}

func (t migrateTarget) env() []string {
	env := os.Environ()
	if t.password != "" {
		env = append(env, "PGPASSWORD="+t.password)
	}
	return env
}
