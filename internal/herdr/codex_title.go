package herdr

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Codex renders tui.terminal_title as the pane title HerdR reports. Sync puts a
// thread identifier in that list; recovery reads it back to prove which pane
// owns a hook. This file defines both sides so they cannot drift.

// CodexTitleKey is the title list's key in Codex's [tui] table.
const CodexTitleKey = "terminal_title"

const (
	codexTitleActivity    = "activity"
	codexTitleSpinner     = "spinner"
	codexTitleSessionID   = "session-id"
	codexTitleThreadID    = "thread-id"
	codexTitleThreadName  = "thread-name"
	codexTitleProjectName = "project-name"
)

// codexRenderedID matches a rendered identity item: a full UUID, or the prefix
// and "..." Codex paints when it shortens one.
var codexRenderedID = regexp.MustCompile(`(?i)(?:^|[^0-9a-f-])([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{5}(?:[0-9a-f]{7}|\.\.\.))`)

// DefaultCodexTitle returns the title items used when the user set none.
func DefaultCodexTitle() []string {
	return []string{codexTitleActivity, codexTitleThreadID, codexTitleThreadName, codexTitleProjectName}
}

// CodexTitleWithThreadID validates a native title list and moves or adds its
// identity item early enough to survive Codex's title cap. An empty list is
// Codex's title opt-out and stays empty.
func CodexTitleWithThreadID(value any) ([]string, error) {
	items, ok := value.([]any)
	if !ok {
		return nil, errors.New("must be a list of non-empty title items")
	}
	if len(items) == 0 {
		return []string{}, nil
	}
	title := make([]string, 0, len(items)+1)
	for _, item := range items {
		name, ok := item.(string)
		if !ok || strings.TrimSpace(name) == "" {
			return nil, errors.New("must contain only non-empty title items")
		}
		title = append(title, name)
	}
	identity := codexTitleThreadID
	for index, item := range title {
		if item != codexTitleThreadID && item != codexTitleSessionID {
			continue
		}
		// Native titles are capped. Move an existing identity token into the
		// same early position we use for a missing token while retaining the
		// user's chosen alias and the relative order of every other item.
		identity = item
		title = append(title[:index], title[index+1:]...)
		break
	}
	insert := 0
	for insert < len(title) && (title[insert] == codexTitleActivity || title[insert] == codexTitleSpinner) {
		insert++
	}
	title = append(title, "")
	copy(title[insert+1:], title[insert:])
	title[insert] = identity
	return title, nil
}

// codexTitleMatchesHook uses the first AL-projected identity token. Native
// title projection puts it before thread names, branch text and later aliases.
// The full resume ID comes from the event, never from reconstructing this token.
func codexTitleMatchesHook(title, hookID string) error {
	for _, match := range codexRenderedID.FindAllStringSubmatchIndex(title, -1) {
		end := match[3]
		if end-match[2] == 36 && end < len(title) && strings.ContainsRune("0123456789abcdefABCDEF-", rune(title[end])) {
			continue
		}
		token := title[match[2]:end]
		if strings.EqualFold(token, hookID) || (strings.HasSuffix(token, "...") && strings.HasPrefix(strings.ToLower(hookID), strings.ToLower(strings.TrimSuffix(token, "...")))) {
			return nil
		}
		return errCodexPaneNoMatch
	}
	return errCodexPaneTitlePending
}

// CodexTitleDisabled reads Codex's supported empty-list title preference.
func CodexTitleDisabled(configTOML []byte) (bool, error) {
	var document struct {
		TUI struct {
			TerminalTitle *[]string `toml:"terminal_title"`
		} `toml:"tui"`
	}
	if err := toml.Unmarshal(configTOML, &document); err != nil {
		return false, fmt.Errorf("decode Codex terminal title configuration: %w", err)
	}
	return document.TUI.TerminalTitle != nil && len(*document.TUI.TerminalTitle) == 0, nil
}
