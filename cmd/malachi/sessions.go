package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ddombrow/malachi/agent/session"
	"github.com/ddombrow/malachi/coding"
)

// listSessionsRun prints the sessions of cwd's project (or the working
// directory, if cwd is empty), newest first, for -list-sessions. Like the
// list an editor gets over ACP, it leaves out those with no messages.
func listSessionsRun(cwd string) int {
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, "malachi:", err)
			return 1
		}
		cwd = wd
	}
	infos, err := session.List(coding.SessionsDir(coding.Home(), cwd))
	if err != nil {
		fmt.Fprintln(os.Stderr, "malachi:", err)
		return 1
	}
	now := time.Now()
	var rows [][4]string
	for _, info := range infos {
		if info.Messages == 0 {
			continue
		}
		count := fmt.Sprintf("%d messages", info.Messages)
		if info.Messages == 1 {
			count = "1 message"
		}
		title := collapseSpace(info.Title)
		if title == "" {
			title = collapseSpace(info.Preview)
		}
		rows = append(rows, [4]string{
			strings.TrimSuffix(filepath.Base(info.Path), ".jsonl"),
			relativeTime(info.Modified, now),
			count,
			truncateRunes(title, 60),
		})
	}
	var widths [4]int
	for _, r := range rows {
		for c := range r {
			widths[c] = max(widths[c], utf8.RuneCountInString(r[c]))
		}
	}
	for _, r := range rows {
		var b strings.Builder
		for c := range r {
			b.WriteString(r[c])
			if c < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[c]-utf8.RuneCountInString(r[c])+3))
			}
		}
		fmt.Println(strings.TrimRight(b.String(), " "))
	}
	return 0
}

// collapseSpace puts s on one line: runs of white space become single spaces,
// and so do control characters, which a terminal would act on.
func collapseSpace(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
}

// truncateRunes returns s if it has at most n runes; otherwise its first
// n-3 runes and "...".
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-3]) + "..."
}

// relativeTime describes t as seen from now, for the session listing.
func relativeTime(t, now time.Time) string {
	d := now.Sub(t)
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return plural(int(d/time.Minute), "minute")
	}
	if d < 24*time.Hour {
		return plural(int(d/time.Hour), "hour")
	}
	// From here on, calendar days: what is before yesterday is 2 days ago,
	// however few hours that is.
	switch days := dayNumber(now) - dayNumber(t); {
	case days <= 1:
		return "yesterday"
	case days < 7:
		return plural(days, "day")
	}
	return t.In(time.Local).Format("2006-01-02")
}

// dayNumber numbers t's local calendar day. The days are counted in UTC,
// where each has 24 hours.
func dayNumber(t time.Time) int {
	y, m, d := t.In(time.Local).Date()
	return int(time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / (24 * 60 * 60))
}

// plural is "N unit ago", with the unit pluralised unless N is 1.
func plural(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s ago", unit)
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}
