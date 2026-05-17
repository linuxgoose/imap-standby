package main

import (
	"bufio"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	imap "github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	_ "github.com/mattn/go-sqlite3"
)

type appConfig struct {
	PrimaryServer string
	PrimaryPort   string
	PrimaryUser   string
	PrimaryPass   string
	StandbyServer string
	StandbyPort   string
	StandbyUser   string
	StandbyPass   string
	DatabasePath  string
}

type messageRow struct {
	folder string
	raw    string
}

func stripBOM(s string) string {
	if strings.HasPrefix(s, "\ufeff") {
		return strings.TrimPrefix(s, "\ufeff")
	}
	return s
}

func cleanValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

func applyEnvKeyValue(cfg *appConfig, key, value string) {
	k := strings.ToUpper(strings.TrimSpace(stripBOM(key)))
	v := cleanValue(value)

	switch k {
	case "IMAP_SERVER":
		cfg.PrimaryServer = v
	case "IMAP_PORT":
		cfg.PrimaryPort = v
	case "IMAP_USER":
		cfg.PrimaryUser = v
	case "IMAP_PASS":
		cfg.PrimaryPass = v
	case "STANDBY_IMAP_SERVER":
		cfg.StandbyServer = v
	case "STANDBY_IMAP_PORT":
		cfg.StandbyPort = v
	case "STANDBY_IMAP_USER":
		cfg.StandbyUser = v
	case "STANDBY_IMAP_PASS":
		cfg.StandbyPass = v
	case "SQLITE_DB_PATH":
		cfg.DatabasePath = v
	}
}

func loadEnvFile(fileName string, cfg *appConfig) {
	f, err := os.Open(fileName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Printf("Note: No %s file found. Relying on defaults/environment.\n", fileName)
			return
		}
		fmt.Printf("Warning: unable to read %s: %v\n", fileName, err)
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}

		applyEnvKeyValue(cfg, line[:eq], line[eq+1:])
	}

	if err := scanner.Err(); err != nil {
		fmt.Printf("Warning: failed while reading %s: %v\n", fileName, err)
	}
}

func loadEnvironment() appConfig {
	cfg := appConfig{
		PrimaryServer: os.Getenv("IMAP_SERVER"),
		PrimaryPort:   os.Getenv("IMAP_PORT"),
		PrimaryUser:   os.Getenv("IMAP_USER"),
		PrimaryPass:   os.Getenv("IMAP_PASS"),
		StandbyServer: os.Getenv("STANDBY_IMAP_SERVER"),
		StandbyPort:   os.Getenv("STANDBY_IMAP_PORT"),
		StandbyUser:   os.Getenv("STANDBY_IMAP_USER"),
		StandbyPass:   os.Getenv("STANDBY_IMAP_PASS"),
		DatabasePath:  os.Getenv("SQLITE_DB_PATH"),
	}

	loadEnvFile(".env", &cfg)

	exe, err := os.Executable()
	if err == nil {
		exeEnvPath := filepath.Join(filepath.Dir(exe), ".env")
		if absExe, err1 := filepath.Abs(exeEnvPath); err1 == nil {
			if absCWD, err2 := filepath.Abs(".env"); err2 == nil {
				if !strings.EqualFold(absExe, absCWD) {
					loadEnvFile(exeEnvPath, &cfg)
				}
			} else {
				loadEnvFile(exeEnvPath, &cfg)
			}
		}
	}

	if cfg.PrimaryServer == "" {
		cfg.PrimaryServer = "imap.mailbox.org"
	}
	if cfg.PrimaryPort == "" {
		cfg.PrimaryPort = "993"
	}
	if cfg.StandbyPort == "" {
		cfg.StandbyPort = "993"
	}
	if cfg.DatabasePath == "" {
		cfg.DatabasePath = "standby.db"
	}

	return cfg
}

func connectIMAP(host, port, user, pass string) (*imapclient.Client, error) {
	addr := host + ":" + port
	c, err := imapclient.DialTLS(addr, &tls.Config{MinVersion: tls.VersionTLS12})
	if err != nil {
		return nil, fmt.Errorf("IMAP dial failed: %w", err)
	}

	if err := c.Login(user, pass); err != nil {
		_ = c.Logout()
		return nil, fmt.Errorf("IMAP login failed: %s:%s: %w", host, port, err)
	}

	return c, nil
}

func openDatabase(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec("PRAGMA busy_timeout = 5000;"); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func ensureSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS folders (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE
		);`,
		`CREATE TABLE IF NOT EXISTS messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			folder_id INTEGER NOT NULL,
			uid INTEGER NOT NULL,
			flags TEXT NOT NULL DEFAULT '',
			subject TEXT NOT NULL DEFAULT '',
			sender TEXT NOT NULL DEFAULT '',
			recipients TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			raw TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(folder_id, uid),
			FOREIGN KEY(folder_id) REFERENCES folders(id)
		);`,
		`CREATE VIRTUAL TABLE IF NOT EXISTS message_fts USING fts5 (
			subject, sender, recipients, body, content='messages', content_rowid='id'
		);`,
		`CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
			INSERT INTO message_fts(rowid, subject, sender, recipients, body)
			VALUES (new.id, new.subject, new.sender, new.recipients, new.body);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
			INSERT INTO message_fts(message_fts, rowid, subject, sender, recipients, body)
			VALUES('delete', old.id, old.subject, old.sender, old.recipients, old.body);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE ON messages BEGIN
			INSERT INTO message_fts(message_fts, rowid, subject, sender, recipients, body)
			VALUES('delete', old.id, old.subject, old.sender, old.recipients, old.body);
			INSERT INTO message_fts(rowid, subject, sender, recipients, body)
			VALUES (new.id, new.subject, new.sender, new.recipients, new.body);
		END;`,
	}

	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}

	return nil
}

func headerValue(headerName, raw string) string {
	prefix := strings.ToLower(headerName) + ":"
	for _, line := range splitRawLines(raw) {
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), prefix) {
			return strings.TrimSpace(line[len(prefix):])
		}
	}
	return ""
}

func splitRawLines(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	return strings.Split(raw, "\n")
}

func extractBody(raw string) string {
	lines := splitRawLines(raw)
	for i := range lines {
		if lines[i] == "" {
			return strings.Join(lines[i+1:], "\n")
		}
	}
	return ""
}

func ensureFolderID(tx *sql.Tx, folder string) (int64, error) {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO folders(name) VALUES(?)`, folder); err != nil {
		return 0, err
	}
	var folderID int64
	if err := tx.QueryRow(`SELECT id FROM folders WHERE name = ?`, folder).Scan(&folderID); err != nil {
		return 0, err
	}
	return folderID, nil
}

func messageExists(tx *sql.Tx, folderID int64, uid uint32) (bool, error) {
	var exists int
	err := tx.QueryRow(`SELECT 1 FROM messages WHERE folder_id = ? AND uid = ? LIMIT 1`, folderID, uid).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func insertMessage(tx *sql.Tx, folderID int64, uid uint32, flags, subject, sender, recipients, body, raw string) error {
	_, err := tx.Exec(
		`INSERT INTO messages(folder_id, uid, flags, subject, sender, recipients, body, raw)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		folderID, uid, flags, subject, sender, recipients, body, raw,
	)
	return err
}

func normalizeFolderName(rawFolder string) string {
	s := strings.TrimSpace(rawFolder)
	p := strings.LastIndexAny(s, " \"")
	if p > 0 && p < len(s)-1 {
		s = strings.TrimSpace(s[p+1:])
	}
	s = strings.ReplaceAll(s, "\"", "")
	if s == "" {
		return "INBOX"
	}
	return s
}

func buildProgressBar(current, total int, width int) string {
	safeTotal := total
	if safeTotal < 1 {
		safeTotal = 1
	}
	safeCurrent := current
	if safeCurrent < 0 {
		safeCurrent = 0
	}
	if safeCurrent > safeTotal {
		safeCurrent = safeTotal
	}
	filled := (safeCurrent * width) / safeTotal
	return "[" + strings.Repeat("#", filled) + strings.Repeat("-", width-filled) + "]"
}

func progressPercent(current, total int) int {
	if total <= 0 {
		return 100
	}
	if current <= 0 {
		return 0
	}
	if current >= total {
		return 100
	}
	return (current * 100) / total
}

func shortenText(v string, maxLen int) string {
	if len(v) <= maxLen {
		return v
	}
	if maxLen <= 3 {
		return v[:maxLen]
	}
	return v[:maxLen-3] + "..."
}

func printFolderProgress(current, total int) {
	fmt.Printf("Folders %s %3d%% (%d/%d)\n", buildProgressBar(current, total, 24), progressPercent(current, total), current, total)
}

func printMessageProgress(current, total, newCount int, folderName string) {
	fmt.Printf("  Messages %s %3d%% (%d/%d) folder=%s new=%d\n",
		buildProgressBar(current, total, 24),
		progressPercent(current, total),
		current,
		total,
		shortenText(folderName, 48),
		newCount,
	)
}

func fetchRawMessage(c *imapclient.Client, seqNum uint32) (uid uint32, flags []string, raw string, err error) {
	seqset := new(imap.SeqSet)
	seqset.AddNum(seqNum)

	section := &imap.BodySectionName{}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchFlags, section.FetchItem()}
	messages := make(chan *imap.Message, 1)
	errCh := make(chan error, 1)

	go func() {
		errCh <- c.Fetch(seqset, items, messages)
	}()

	msg := <-messages
	if msg == nil {
		if err := <-errCh; err != nil {
			return 0, nil, "", err
		}
		return 0, nil, "", fmt.Errorf("empty fetch response for sequence %d", seqNum)
	}

	body := msg.GetBody(section)
	if body == nil {
		if err := <-errCh; err != nil {
			return 0, nil, "", err
		}
		return msg.Uid, flagsToStrings(msg.Flags), "", fmt.Errorf("missing body for sequence %d", seqNum)
	}

	blob, readErr := io.ReadAll(body)
	if readErr != nil {
		return 0, nil, "", readErr
	}

	if err := <-errCh; err != nil {
		return 0, nil, "", err
	}

	return msg.Uid, flagsToStrings(msg.Flags), string(blob), nil
}

func flagsToStrings(flags []string) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		out = append(out, f)
	}
	return out
}

func listFolders(c *imapclient.Client) ([]string, error) {
	mailboxes := make(chan *imap.MailboxInfo, 64)
	errCh := make(chan error, 1)

	go func() {
		errCh <- c.List("", "*", mailboxes)
	}()

	folders := make([]string, 0, 64)
	for mb := range mailboxes {
		folders = append(folders, normalizeFolderName(mb.Name))
	}

	if err := <-errCh; err != nil {
		return nil, err
	}
	if len(folders) == 0 {
		folders = append(folders, "INBOX")
	}
	return folders, nil
}

func runSync(cfg appConfig) error {
	if cfg.PrimaryServer == "" || cfg.PrimaryUser == "" || cfg.PrimaryPass == "" {
		return fmt.Errorf("Primary IMAP settings are required (IMAP_SERVER, IMAP_USER, IMAP_PASS)")
	}

	fmt.Printf("Sync: opening database %s\n", cfg.DatabasePath)
	db, err := openDatabase(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return err
	}

	source, err := connectIMAP(cfg.PrimaryServer, cfg.PrimaryPort, cfg.PrimaryUser, cfg.PrimaryPass)
	if err != nil {
		return fmt.Errorf("Unable to authenticate against primary IMAP account: %w", err)
	}
	defer source.Logout()

	folders, err := listFolders(source)
	if err != nil {
		fmt.Println("Warning: LIST failed, fallback to INBOX only.")
		folders = []string{"INBOX"}
	}

	fmt.Printf("Sync: discovered %d folder(s).\n", len(folders))
	imported := 0
	processedFolders := 0

	for _, folder := range folders {
		status, selErr := source.Select(folder, false)
		if selErr != nil {
			fmt.Printf("Skipping folder (cannot select): %s\n", folder)
			processedFolders++
			printFolderProgress(processedFolders, len(folders))
			continue
		}

		fmt.Printf("Folder %s has %d message(s).\n", folder, status.Messages)
		printMessageProgress(0, int(status.Messages), 0, folder)
		folderImported := 0
		lastMessagePercent := -1

		tx, err := db.Begin()
		if err != nil {
			return err
		}

		folderID, err := ensureFolderID(tx, folder)
		if err != nil {
			_ = tx.Rollback()
			return err
		}

		for i := 1; i <= int(status.Messages); i++ {
			seq := uint32(i)
			uid, _, _, fetchMetaErr := fetchRawMessageMeta(source, seq)
			if fetchMetaErr != nil {
				uid = seq
			}

			exists, err := messageExists(tx, folderID, uid)
			if err != nil {
				_ = tx.Rollback()
				return err
			}

			if !exists {
				uidFetched, flags, raw, err := fetchRawMessage(source, seq)
				if err != nil {
					fmt.Printf("Warning: unable to fetch message #%d in %s\n", i, folder)
				} else {
					if uidFetched != 0 {
						uid = uidFetched
					}
					subject := headerValue("Subject", raw)
					sender := headerValue("From", raw)
					recipients := headerValue("To", raw)
					body := extractBody(raw)
					flagString := strings.Join(flags, " ")
					if err := insertMessage(tx, folderID, uid, flagString, subject, sender, recipients, body, raw); err != nil {
						_ = tx.Rollback()
						return err
					}
					imported++
					folderImported++
				}
			}

			currentPercent := progressPercent(i, int(status.Messages))
			if i == int(status.Messages) || currentPercent >= lastMessagePercent+10 {
				printMessageProgress(i, int(status.Messages), folderImported, folder)
				lastMessagePercent = currentPercent
			}
		}

		if err := tx.Commit(); err != nil {
			return err
		}

		processedFolders++
		printFolderProgress(processedFolders, len(folders))
	}

	fmt.Printf("Sync completed. Imported %d new message(s).\n", imported)
	return nil
}

func fetchRawMessageMeta(c *imapclient.Client, seqNum uint32) (uid uint32, flags []string, raw string, err error) {
	seqset := new(imap.SeqSet)
	seqset.AddNum(seqNum)

	items := []imap.FetchItem{imap.FetchUid}
	messages := make(chan *imap.Message, 1)
	errCh := make(chan error, 1)

	go func() {
		errCh <- c.Fetch(seqset, items, messages)
	}()

	msg := <-messages
	if msg == nil {
		if err := <-errCh; err != nil {
			return 0, nil, "", err
		}
		return 0, nil, "", fmt.Errorf("empty fetch response for sequence %d", seqNum)
	}
	if err := <-errCh; err != nil {
		return 0, nil, "", err
	}
	return msg.Uid, nil, "", nil
}

func runSearch(cfg appConfig, queryText string, limit int) error {
	if strings.TrimSpace(queryText) == "" {
		return fmt.Errorf("Search query is empty. Use: standby search \"invoice\"")
	}

	db, err := openDatabase(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return err
	}

	rows, err := db.Query(`
		SELECT f.name, m.uid, m.subject, snippet(message_fts, 3, '[', ']', '...', 12) AS snip
		FROM message_fts
		JOIN messages m ON m.id = message_fts.rowid
		JOIN folders f ON f.id = m.folder_id
		WHERE message_fts MATCH ?
		ORDER BY bm25(message_fts)
		LIMIT ?
	`, queryText, limit)
	if err != nil {
		return err
	}
	defer rows.Close()

	found := false
	fmt.Printf("Matches for %q:\n", queryText)
	for rows.Next() {
		found = true
		var folder string
		var uid int64
		var subject string
		var snip string
		if err := rows.Scan(&folder, &uid, &subject, &snip); err != nil {
			return err
		}
		fmt.Printf("- Folder=%s UID=%d Subject=%q\n", folder, uid, subject)
		fmt.Printf("  %s\n", snip)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	if !found {
		fmt.Printf("No matches found for: %s\n", queryText)
	}

	return nil
}

func ensureTargetFolder(c *imapclient.Client, folder string) error {
	if _, err := c.Select(folder, false); err == nil {
		return nil
	}
	if err := c.Create(folder); err != nil {
		return err
	}
	_, err := c.Select(folder, false)
	return err
}

func loadMessagesForFailover(db *sql.DB, folderFilter string, maxMessages int) ([]messageRow, error) {
	query := `
		SELECT f.name, m.raw FROM messages m
		JOIN folders f ON f.id = m.folder_id
		WHERE (? = '' OR f.name = ?)
		ORDER BY f.name, m.id
	`
	args := []any{folderFilter, folderFilter}
	if maxMessages > 0 {
		query += " LIMIT ?"
		args = append(args, maxMessages)
	}

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]messageRow, 0, 256)
	for rows.Next() {
		var r messageRow
		if err := rows.Scan(&r.folder, &r.raw); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func runFailover(cfg appConfig, folderFilter string, maxMessages int) error {
	if cfg.StandbyServer == "" || cfg.StandbyUser == "" || cfg.StandbyPass == "" {
		return fmt.Errorf("Standby IMAP settings are required (STANDBY_IMAP_SERVER, STANDBY_IMAP_USER, STANDBY_IMAP_PASS)")
	}

	db, err := openDatabase(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := ensureSchema(db); err != nil {
		return err
	}

	target, err := connectIMAP(cfg.StandbyServer, cfg.StandbyPort, cfg.StandbyUser, cfg.StandbyPass)
	if err != nil {
		return fmt.Errorf("Unable to authenticate against standby IMAP account: %w", err)
	}
	defer target.Logout()

	rows, err := loadMessagesForFailover(db, folderFilter, maxMessages)
	if err != nil {
		return err
	}

	uploaded := 0
	for _, r := range rows {
		if err := ensureTargetFolder(target, r.folder); err != nil {
			return fmt.Errorf("Cannot select/create target folder: %s", r.folder)
		}
		if err := target.Append(r.folder, nil, time.Now(), strings.NewReader(r.raw)); err != nil {
			fmt.Printf("Warning: append failed for folder %s.\n", r.folder)
			continue
		}
		uploaded++
	}

	fmt.Printf("Failover completed. Uploaded %d message(s).\n", uploaded)
	return nil
}

func showHelp() {
	fmt.Println("IMAP Standby Mirror")
	fmt.Println("Usage:")
	fmt.Println("  standby sync")
	fmt.Println("  standby search <query> [limit]")
	fmt.Println("  standby failover [folder] [limit]")
	fmt.Println("")
	fmt.Println("Environment (.env or process env):")
	fmt.Println("  IMAP_SERVER, IMAP_PORT, IMAP_USER, IMAP_PASS")
	fmt.Println("  STANDBY_IMAP_SERVER, STANDBY_IMAP_PORT, STANDBY_IMAP_USER, STANDBY_IMAP_PASS")
	fmt.Println("  SQLITE_DB_PATH (default: standby.db)")
}

func run(args []string) error {
	cfg := loadEnvironment()

	if len(args) == 0 {
		showHelp()
		return nil
	}

	command := strings.ToLower(args[0])
	switch command {
	case "sync":
		return runSync(cfg)
	case "search":
		if len(args) < 2 {
			return fmt.Errorf("Missing search query.")
		}
		limit := 20
		if len(args) >= 3 {
			limit = atoiDefault(args[2], 20)
		}
		return runSearch(cfg, args[1], limit)
	case "failover", "--failover":
		folder := ""
		if len(args) >= 2 {
			folder = args[1]
		}
		limit := 0
		if len(args) >= 3 {
			limit = atoiDefault(args[2], 0)
		}
		return runFailover(cfg, folder, limit)
	default:
		showHelp()
		return fmt.Errorf("unknown command: %s", command)
	}
}

func atoiDefault(s string, d int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return d
	}
	return n
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Printf("ERROR: %s\n", err)
		os.Exit(1)
	}
}
