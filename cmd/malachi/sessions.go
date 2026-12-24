package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ddombrow/malachi/agent/session"
	"github.com/ddombrow/malachi/coding"
)

// listSessionsRun prints the sessions of cwd's project (or the working
// directory, if cwd is empty), newest first, for -list-sessions.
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
	rows := make([][4]string, len(infos))
	for i, info := range infos {
		count := fmt.Sprintf("%d messages", info.Messages)
		if info.Messages == 1 {
			count = "1 message"
		}
		title := collapseSpace(info.Title)
		if title == "" {
			title = collapseSpace(info.Preview)
		}
		rows[i] = [4]string{
			strings.TrimSuffix(filepath.Base(info.Path), ".jsonl"),
			relativeTime(info.Modified, now),
			count,
			truncateRunes(title, 60),
		}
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

// collapseSpace joins s's fields with single spaces.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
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
	// The previous calendar day is "yesterday" even when it is less than a
	// day ago, so that 23:00 yesterday reads as yesterday at 15:00 today.
	lt, ln := t.In(time.Local), now.In(time.Local)
	y, m, dd := ln.Date()
	if sameDay(lt, time.Date(y, m, dd-1, 0, 0, 0, 0, time.Local)) {
		return "yesterday"
	}
	if d < 24*time.Hour {
		return plural(int(d/time.Hour), "hour")
	}
	if d < 7*24*time.Hour {
		return plural(int(d/(24*time.Hour)), "day")
	}
	return lt.Format("2006-01-02")
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// plural is "N unit ago", with the unit pluralised unless N is 1.
func plural(n int, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s ago", unit)
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}
