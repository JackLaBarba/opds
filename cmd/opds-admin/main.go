package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/JackLaBarba/opds/internal/admin"
	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/storage"
)

type globalConfig struct {
	bucket    string
	localDir  string
	project   string
	secret    string
	usersFile string
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage()
		return nil
	}

	cfg := globalConfig{
		bucket:    os.Getenv("OPDS_BUCKET"),
		localDir:  os.Getenv("OPDS_LOCAL_DIR"),
		project:   os.Getenv("OPDS_PROJECT"),
		secret:    envOrDefault("OPDS_SECRET", "opds-users"),
		usersFile: os.Getenv("OPDS_USERS_FILE"),
	}

	// Allow global flags before the subcommand as well as on each subcommand.
	topFS := flag.NewFlagSet("opds-admin", flag.ContinueOnError)
	bindGlobalFlags(topFS, &cfg)
	if err := topFS.Parse(args); err != nil {
		return err
	}
	rest := topFS.Args()
	if len(rest) == 0 {
		printUsage()
		return nil
	}

	ctx := context.Background()
	cmd, subArgs := rest[0], rest[1:]

	switch cmd {
	case "add":
		return runAdd(ctx, cfg, subArgs)
	case "list":
		return runList(ctx, cfg, subArgs)
	case "edit":
		return runEdit(ctx, cfg, subArgs)
	case "remove":
		return runRemove(ctx, cfg, subArgs)
	case "rebuild-index":
		return runRebuild(ctx, cfg, subArgs)
	case "user":
		return runUser(ctx, cfg, subArgs)
	default:
		return fmt.Errorf("unknown command %q (run 'opds-admin help')", cmd)
	}
}

func bindGlobalFlags(fs *flag.FlagSet, cfg *globalConfig) {
	fs.StringVar(&cfg.bucket, "bucket", cfg.bucket, "GCS bucket name (or OPDS_BUCKET)")
	fs.StringVar(&cfg.localDir, "local-dir", cfg.localDir, "Local storage directory instead of GCS (or OPDS_LOCAL_DIR)")
	fs.StringVar(&cfg.project, "project", cfg.project, "GCP project ID for Secret Manager (or OPDS_PROJECT)")
	fs.StringVar(&cfg.secret, "secret", cfg.secret, "Secret Manager secret name (or OPDS_SECRET)")
	fs.StringVar(&cfg.usersFile, "users-file", cfg.usersFile, "Local users JSON file instead of Secret Manager (or OPDS_USERS_FILE)")
}

func openStore(ctx context.Context, cfg globalConfig) (storage.Store, error) {
	if cfg.localDir != "" {
		return storage.NewLocalStore(cfg.localDir)
	}
	if cfg.bucket != "" {
		return storage.NewGCSStore(ctx, cfg.bucket)
	}
	return nil, errors.New("specify --bucket / OPDS_BUCKET (or --local-dir / OPDS_LOCAL_DIR for local dev)")
}

func openUsersBackend(ctx context.Context, cfg globalConfig) (admin.UsersBackend, error) {
	if cfg.usersFile != "" {
		return admin.NewLocalUsersBackend(cfg.usersFile), nil
	}
	if cfg.project != "" {
		return admin.NewSecretManagerUsersBackend(ctx, cfg.project, cfg.secret)
	}
	return nil, errors.New("specify --project / OPDS_PROJECT (or --users-file / OPDS_USERS_FILE for local dev)")
}

func runAdd(ctx context.Context, cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	bindGlobalFlags(fs, &cfg)
	var (
		title       string
		authorsCSV  string
		series      string
		seriesIndex string
		tagsCSV     string
		summary     string
		language    string
		force       bool
	)
	fs.StringVar(&title, "title", "", "Override book title")
	fs.StringVar(&authorsCSV, "author", "", "Override author(s), comma-separated")
	fs.StringVar(&series, "series", "", "Override series name")
	fs.StringVar(&seriesIndex, "series-index", "", "Override series index (number)")
	fs.StringVar(&tagsCSV, "tags", "", "Override tags, comma-separated")
	fs.StringVar(&summary, "summary", "", "Override book summary/description")
	fs.StringVar(&language, "language", "", "Override language code (e.g. en)")
	fs.BoolVar(&force, "force", false, "Add as a new entry even if a matching book or SHA-256 already exists")
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	files := fs.Args()
	if len(files) == 0 {
		return errors.New("usage: opds-admin add [flags] <file.epub> [...]")
	}

	opts := admin.AddOptions{
		Title:    title,
		Authors:  splitCSV(authorsCSV),
		Series:   series,
		Tags:     splitCSV(tagsCSV),
		Summary:  summary,
		Language: language,
		Force:    force,
	}
	if seriesIndex != "" {
		v, err := parseFiniteFlagFloat(seriesIndex)
		if err != nil {
			return fmt.Errorf("invalid --series-index %q: %w", seriesIndex, err)
		}
		opts.SeriesIndex = &v
	}

	store, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	for _, f := range files {
		book, status, err := admin.AddBook(ctx, store, f, opts)
		if err != nil {
			return err
		}
		if status == admin.AddSkipped {
			fmt.Printf("SKIP (already in library): %s  [%s]\n", book.Title, book.ID)
			continue
		}
		coverNote := "no cover"
		if book.Cover != nil {
			coverNote = "with cover"
		}
		label := "ADDED"
		if status == admin.AddUpdated {
			label = "UPDATED"
		}
		fmt.Printf("%s: %s (%s)  [%s]\n", label, book.Title, coverNote, book.ID)
	}
	return nil
}

func runList(ctx context.Context, cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	bindGlobalFlags(fs, &cfg)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	store, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	books, err := admin.ListBooks(ctx, store)
	if err != nil {
		return err
	}
	if len(books) == 0 {
		fmt.Println("Library is empty.")
		return nil
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tTITLE\tAUTHORS\tSERIES\tSIZE")
	for _, b := range books {
		var authorNames []string
		for _, a := range b.Authors {
			authorNames = append(authorNames, a.Name)
		}
		series := b.Series
		if series != "" && b.SeriesIndex > 0 {
			series = fmt.Sprintf("%s #%g", series, b.SeriesIndex)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.1f MB\n",
			b.ID, b.Title, strings.Join(authorNames, ", "), series, float64(b.File.SizeBytes)/(1024*1024))
	}
	return tw.Flush()
}

func runEdit(ctx context.Context, cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("edit", flag.ContinueOnError)
	bindGlobalFlags(fs, &cfg)
	var (
		title       string
		authorsCSV  string
		series      string
		seriesIndex string
		tagsCSV     string
		summary     string
		language    string
		publisher   string
		published   string
		isbn        string
	)
	fs.StringVar(&title, "title", "", "New title")
	fs.StringVar(&authorsCSV, "author", "", "New authors (comma-separated)")
	fs.StringVar(&series, "series", "", "New series name")
	fs.StringVar(&seriesIndex, "series-index", "", "New series index")
	fs.StringVar(&tagsCSV, "tags", "", "New tags (comma-separated)")
	fs.StringVar(&summary, "summary", "", "New summary")
	fs.StringVar(&language, "language", "", "New language")
	fs.StringVar(&publisher, "publisher", "", "New publisher")
	fs.StringVar(&published, "published", "", "New publication date")
	fs.StringVar(&isbn, "isbn", "", "New ISBN")
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: opds-admin edit [flags] <book-id>")
	}
	bookID := fs.Arg(0)

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	var opts admin.EditOptions
	if setFlags["title"] {
		opts.Title = &title
	}
	if setFlags["author"] {
		opts.Authors = splitCSV(authorsCSV)
		if opts.Authors == nil {
			opts.Authors = []string{}
		}
	}
	if setFlags["series"] {
		opts.Series = &series
	}
	if setFlags["series-index"] {
		v, err := parseFiniteFlagFloat(seriesIndex)
		if err != nil {
			return fmt.Errorf("invalid --series-index %q: %w", seriesIndex, err)
		}
		opts.SeriesIndex = &v
	}
	if setFlags["tags"] {
		opts.Tags = splitCSV(tagsCSV)
		if opts.Tags == nil {
			opts.Tags = []string{}
		}
	}
	if setFlags["summary"] {
		opts.Summary = &summary
	}
	if setFlags["language"] {
		opts.Language = &language
	}
	if setFlags["publisher"] {
		opts.Publisher = &publisher
	}
	if setFlags["published"] {
		opts.Published = &published
	}
	if setFlags["isbn"] {
		opts.ISBN = &isbn
	}

	store, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	updated, err := admin.EditBook(ctx, store, bookID, opts)
	if err != nil {
		return err
	}
	fmt.Printf("UPDATED: %s  [%s]\n", updated.Title, updated.ID)
	return nil
}

func runRemove(ctx context.Context, cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	bindGlobalFlags(fs, &cfg)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: opds-admin remove [flags] <book-id>")
	}
	store, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	removed, err := admin.RemoveBook(ctx, store, fs.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("REMOVED: %s  [%s]\n", removed.Title, removed.ID)
	return nil
}

func runRebuild(ctx context.Context, cfg globalConfig, args []string) error {
	fs := flag.NewFlagSet("rebuild-index", flag.ContinueOnError)
	bindGlobalFlags(fs, &cfg)
	if err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	store, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer store.Close()

	cat, err := admin.RebuildIndex(ctx, store)
	if err != nil {
		return err
	}
	fmt.Printf("REBUILT catalog.json with %d book(s).\n", len(cat.Books))
	return nil
}

func runUser(ctx context.Context, cfg globalConfig, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: opds-admin user <add|list|remove> [flags]")
	}
	action, rest := args[0], args[1:]

	switch action {
	case "add":
		fs := flag.NewFlagSet("user add", flag.ContinueOnError)
		bindGlobalFlags(fs, &cfg)
		var (
			passwordStdin bool
			generate      bool
			diceware      bool
			words         int
		)
		fs.BoolVar(&passwordStdin, "password-stdin", false, "Read password from stdin instead of prompting interactively")
		fs.BoolVar(&generate, "generate", false, "Generate a random 20-character alphanumeric password and print it once")
		fs.BoolVar(&diceware, "diceware", false, "Generate a typeable Diceware passphrase (e.g. acorn-maple-river-cloud-tiger) and print it once")
		fs.IntVar(&words, "words", auth.DefaultDicewareWords, "Number of words for --diceware (4-12)")
		if err := parseInterspersedFlags(fs, rest); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: opds-admin user add [flags] <username>")
		}
		username := fs.Arg(0)

		modeCount := 0
		if passwordStdin {
			modeCount++
		}
		if generate {
			modeCount++
		}
		if diceware {
			modeCount++
		}
		if modeCount > 1 {
			return errors.New("specify at most one of --diceware, --generate, or --password-stdin")
		}

		var (
			password string
			err      error
		)
		switch {
		case diceware:
			password, err = auth.GenerateDiceware(words)
		case generate:
			password, err = auth.GeneratePassword(20)
		default:
			password, err = readPassword(username, passwordStdin)
		}
		if err != nil {
			return err
		}
		if err := auth.ValidatePassword(password); err != nil {
			return err
		}
		backend, err := openUsersBackend(ctx, cfg)
		if err != nil {
			return err
		}
		defer backend.Close()

		if err := admin.AddOrUpdateUser(ctx, backend, username, password); err != nil {
			return err
		}
		fmt.Printf("SAVED user %q.\n", username)
		if diceware || generate {
			fmt.Printf("Generated password (shown once): %s\n", password)
		}
		return nil

	case "list":
		fs := flag.NewFlagSet("user list", flag.ContinueOnError)
		bindGlobalFlags(fs, &cfg)
		if err := parseInterspersedFlags(fs, rest); err != nil {
			return err
		}
		backend, err := openUsersBackend(ctx, cfg)
		if err != nil {
			return err
		}
		defer backend.Close()

		users, err := admin.ListUsers(ctx, backend)
		if err != nil {
			return err
		}
		if len(users) == 0 {
			fmt.Println("No users configured.")
			return nil
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "USERNAME\tCREATED")
		for _, u := range users {
			fmt.Fprintf(tw, "%s\t%s\n", u.Username, u.CreatedAt.Format("2006-01-02 15:04:05Z"))
		}
		return tw.Flush()

	case "remove":
		fs := flag.NewFlagSet("user remove", flag.ContinueOnError)
		bindGlobalFlags(fs, &cfg)
		if err := parseInterspersedFlags(fs, rest); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: opds-admin user remove [flags] <username>")
		}
		backend, err := openUsersBackend(ctx, cfg)
		if err != nil {
			return err
		}
		defer backend.Close()

		if err := admin.RemoveUser(ctx, backend, fs.Arg(0)); err != nil {
			return err
		}
		fmt.Printf("REMOVED user %q.\n", fs.Arg(0))
		return nil

	default:
		return fmt.Errorf("unknown user subcommand %q (expected add, list, or remove)", action)
	}
}

type boolFlag interface {
	IsBoolFlag() bool
}

// parseInterspersedFlags reorders flags placed after positional arguments before calling fs.Parse,
// so both "opds-admin edit --title X <id>" and "opds-admin edit <id> --title X" work as expected.
func parseInterspersedFlags(fs *flag.FlagSet, args []string) error {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			// If it is not "-flag=val", check whether the registered flag expects a separate value token.
			if !strings.Contains(a, "=") {
				name := strings.TrimLeft(a, "-")
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(boolFlag); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flags = append(flags, args[i])
						}
					}
				}
			}
			continue
		}
		positional = append(positional, a)
	}
	reordered := make([]string, 0, len(flags)+len(positional)+1)
	reordered = append(reordered, flags...)
	if len(positional) > 0 {
		reordered = append(reordered, "--")
		reordered = append(reordered, positional...)
	}
	return fs.Parse(reordered)
}

func parseFiniteFlagFloat(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("must be a finite number")
	}
	return v, nil
}

func readPassword(username string, fromStdin bool) (string, error) {
	if fromStdin {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		pw := strings.TrimRight(line, "\r\n")
		if err := auth.ValidatePassword(pw); err != nil {
			return "", err
		}
		return pw, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("stdin is not a terminal; pass --password-stdin, --diceware, or --generate")
	}
	fmt.Fprintf(os.Stderr, "Password for %s (min %d chars): ", username, auth.MinPasswordLength)
	pw1, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "Confirm password: ")
	pw2, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(pw1) != string(pw2) {
		return "", errors.New("passwords do not match")
	}
	if err := auth.ValidatePassword(string(pw1)); err != nil {
		return "", err
	}
	return string(pw1), nil
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func envOrDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func printUsage() {
	fmt.Print(`opds-admin - manage ebooks and friend accounts for the OPDS server

Usage:
  opds-admin [global flags] <command> [command flags]

Commands:
  add <file.epub> [...]      Extract metadata/cover, upload EPUB, and update catalog.json
  list                       List all books in the catalog
  edit <book-id>             Update metadata fields for a book
  remove <book-id>           Remove a book and its covers from storage
  rebuild-index              Rebuild catalog.json from all EPUBs in storage
  user add <username>        Add or update a friend login (interactive, --diceware, or --generate)
  user list                  List configured friend usernames
  user remove <username>     Revoke a friend login

Environment variables (or pass as flags):
  OPDS_BUCKET       GCS bucket name (--bucket)
  OPDS_PROJECT      GCP project ID for Secret Manager (--project)
  OPDS_SECRET       Secret Manager secret ID, default "opds-users" (--secret)
  OPDS_LOCAL_DIR    Local directory storage for offline dev (--local-dir)
  OPDS_USERS_FILE   Local users.json file for offline dev (--users-file)
`)
}
