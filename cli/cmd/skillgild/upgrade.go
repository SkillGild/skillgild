package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/SkillGild/skillgild/cli/internal/agentclient"
)

// upgradeURL is where `skillgild upgrade` and the prompts send people: the pricing
// page, which shows the exact price in the visitor's own currency.
const upgradeURL = "https://skillgild.dev/pricing?ref=cli#plans"

// proPitch matches the API's wording; the API is the source of truth when it sends one.
const proPitch = "SkillGild Pro unlocks unlimited runs of every skill, Pro-only skills included, for ₹9 a month in India or about $1 a month elsewhere."

// nudgeEvery keeps the after-run suggestion to at most one a day.
const nudgeEvery = 24 * time.Hour

func interactive() bool {
	in := isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())
	out := isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd())
	return in && out
}

// upgradeCommand opens the payment page.
func upgradeCommand() error {
	fmt.Println(proPitch)
	fmt.Printf("Opening %s\n", upgradeURL)
	openBrowser(upgradeURL)
	return nil
}

// confirm asks a yes/no question on the terminal; def is the answer to a bare Enter.
func confirm(question string, def bool) bool {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	fmt.Fprintf(os.Stderr, "%s %s ", question, hint)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "":
		return def
	case "y", "yes":
		return true
	}
	return false
}

// offerUpgradeOnLimit follows a printed refusal that Pro would have avoided (out of free runs,
// or a Pro-only skill) with a way to pay. Agents and scripts get the command to run;
// a person at a terminal is asked whether to open the payment page now.
func offerUpgradeOnLimit(err error) {
	var apiErr *agentclient.APIError
	if !errors.As(err, &apiErr) || (apiErr.Code != "quota_exceeded" && apiErr.Code != "entitlement_required") {
		return
	}
	if !interactive() {
		fmt.Fprintln(os.Stderr, "Run `skillgild upgrade` to open the payment page.")
		return
	}
	if confirm("Open the payment page now?", true) {
		openBrowser(upgradeURL)
		fmt.Fprintf(os.Stderr, "Opened %s. Once you have paid, run the same command again.\n", upgradeURL)
	}
}

// nudgeAfterRun suggests Pro after a successful Free-plan run, at most once a day and
// only to a person at a terminal, never to an agent reading the output.
func nudgeAfterRun(usage *agentclient.Usage) {
	if usage == nil || usage.Upgrade == nil || !interactive() || recentlyNudged() {
		return
	}
	message := usage.Upgrade.Message
	if message == "" {
		message = proPitch
	}
	fmt.Fprintf(os.Stderr, "\nHappy with that? %s\n", message)
	if confirm("Open the payment page?", false) {
		openBrowser(upgradeURL)
		fmt.Fprintf(os.Stderr, "Opened %s\n", upgradeURL)
	} else {
		fmt.Fprintln(os.Stderr, "Any time: `skillgild upgrade`.")
	}
}

// recentlyNudged reports whether a nudge was shown within nudgeEvery, and records this
// one if not. Without a config directory it says yes, so nothing repeats every run.
func recentlyNudged() bool {
	dir, err := os.UserConfigDir()
	if err != nil {
		return true
	}
	path := filepath.Join(dir, "skillgild", "last-pro-nudge")
	if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < nudgeEvery {
		return true
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return true
	}
	_ = os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)), 0o600)
	return false
}
