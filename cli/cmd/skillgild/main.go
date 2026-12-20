package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/SkillGild/skillgild/cli/internal/agentclient"
)

const defaultAPIURL = "https://api.skillgild.dev/v1"

// version is set by the release build with -ldflags "-X main.version=v1.2.3".
var version = "dev"

var safeSkillSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func main() {
	cleanupOldExecutable()
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	ctx := context.Background()
	baseURL := os.Getenv("SKILLGILD_API_URL")
	if baseURL == "" {
		baseURL = defaultAPIURL
	}
	var err error
	switch os.Args[1] {
	case "setup":
		err = setup(ctx, baseURL, os.Args[2:])
	case "login":
		err = login(ctx, baseURL)
	case "logout":
		err = logout(ctx, baseURL)
	case "status":
		err = status(ctx, baseURL)
	case "search":
		err = search(ctx, baseURL, strings.Join(os.Args[2:], " "))
	case "install":
		err = install(ctx, baseURL, os.Args[2:])
	case "pack":
		err = pack(ctx, baseURL, os.Args[2:])
	case "run":
		err = run(ctx, baseURL, os.Args[2:])
	case "session":
		err = startSession(ctx, baseURL, os.Args[2:])
	case "call":
		err = callTool(ctx, baseURL, os.Args[2:])
	case "end":
		err = endSession(ctx, baseURL, os.Args[2:])
	case "connect":
		err = connect(os.Args[2:])
	case "update":
		err = updateCommand(ctx)
	case "mcp":
		err = serveMCP(ctx, baseURL)
	case "upgrade", "pro":
		err = upgradeCommand()
	case "version", "-v", "--version":
		fmt.Printf("skillgild %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	case "help", "-h", "--help":
		usage()
	default:
		// A command this version does not know may come from a newer release.
		updateAndRetry(ctx, os.Args[1:])
		fmt.Fprintf(os.Stderr, "skillgild: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if errors.Is(err, errNeedsNewer) {
		updateAndRetry(ctx, os.Args[1:])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "skillgild:", err)
		offerUpgradeOnLimit(err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "SkillGild agent CLI\n\nUsage:\n  skillgild setup [--agent claude-code|codex|cursor|gemini-cli|antigravity|antigravity-cli]\n  skillgild login\n  skillgild status\n  skillgild search [query]\n  skillgild install <skill-slug> [--agent shared|codex|cursor|claude-code|gemini-cli|antigravity|antigravity-cli] [--target path] [--force] [--no-setup]\n  skillgild pack install <pack-slug> [--agent shared|codex|cursor|claude-code|gemini-cli|antigravity|antigravity-cli] [--target path] [--force] [--no-setup]\n  skillgild run <skill-id-or-slug> --input '{\"prompt\":\"...\"}' [--idempotency-key value]\n  skillgild session <skill-id-or-slug>\n  skillgild call <session-id> <tool> --input '{...}'\n  skillgild end <session-id>\n  skillgild upgrade   open the SkillGild Pro payment page\n  skillgild connect claude-code|codex|cursor|gemini-cli|antigravity|antigravity-cli\n  skillgild mcp\n  skillgild update\n  skillgild logout\n  skillgild version\n\nEnvironment:\n  SKILLGILD_API_URL   API endpoint (default "+defaultAPIURL+"; use http://localhost:8080/v1 for a local API)\n  SKILLGILD_API_KEY   use this API key instead of the one saved by `skillgild login`\n  SKILLGILD_NO_AUTO_UPDATE=1  never update automatically when a command or --agent preset is unknown")
}

// newClient returns an API client. Signed-in clients load the credential lazily, so
// a long-running MCP server picks up a login that happens after it started.
func newClient(baseURL string, authenticated bool) (*agentclient.Client, error) {
	api, err := agentclient.New(baseURL, "")
	if err != nil {
		return nil, err
	}
	api.UserAgent = fmt.Sprintf("skillgild-cli/%s (%s/%s)", version, runtime.GOOS, runtime.GOARCH)
	if authenticated {
		api.LoadKey = agentclient.LoadAPIKey
	}
	return api, nil
}

func login(ctx context.Context, baseURL string) error {
	api, err := newClient(baseURL, false)
	if err != nil {
		return err
	}
	if os.Getenv(agentclient.EnvAPIKey) != "" {
		fmt.Fprintf(os.Stderr, "Note: %s is set and takes precedence over the credential this login saves.\n", agentclient.EnvAPIKey)
	}
	// The credential this login replaces. It is revoked only after the new one is
	// saved, so a login that times out leaves the existing connection working.
	previous, _ := agentclient.LoadStoredAPIKey()

	deviceName, _ := os.Hostname()
	if strings.TrimSpace(deviceName) == "" {
		deviceName = "SkillGild CLI device"
	}
	device, err := api.DeviceAuthorization(ctx, deviceName)
	if err != nil {
		return err
	}
	fmt.Printf("Open %s\nEnter code: %s\n", device.VerificationURI, device.UserCode)
	openBrowser(device.VerificationURI)
	interval := time.Duration(device.IntervalSeconds) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	// The server says when the code expires; a client clock that is far off must not
	// end the wait early, so anything outside the server's window falls back to it.
	wait := time.Until(device.ExpiresAt)
	if wait <= 0 || wait > 15*time.Minute {
		wait = 10 * time.Minute
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("authorization expired; run `skillgild login` again")
		case <-ticker.C:
			state, secret, err := api.PollDevice(ctx, device.DeviceCode)
			var apiErr *agentclient.APIError
			if errors.As(err, &apiErr) && apiErr.Code == "slow_down" {
				continue
			}
			if err != nil {
				return err
			}
			if state != "authorized" {
				continue
			}
			source, err := agentclient.StoreAPIKey(secret)
			if err != nil {
				return fmt.Errorf("authorization succeeded, but the credential could not be saved: %w", err)
			}
			if previous != "" && previous != secret {
				revokePrevious(ctx, baseURL, previous)
			}
			fmt.Printf("Connected. SkillGild saved your revocable credential in %s.\n", source)
			if source == agentclient.SourceFile {
				if path, err := agentclient.CredentialFilePath(); err == nil {
					fmt.Printf("No operating system credential store was available, so it is in %s, readable only by you.\n", path)
				}
			}
			return nil
		}
	}
}

// revokePrevious revokes the credential a new login replaced. Without this, every
// login added a key until the account's five-key limit blocked the next one.
func revokePrevious(ctx context.Context, baseURL, previous string) {
	old, err := agentclient.New(baseURL, previous)
	if err != nil {
		return
	}
	revokeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := old.Logout(revokeCtx); err != nil {
		var apiErr *agentclient.APIError
		if errors.As(err, &apiErr) && apiErr.Status == 401 {
			return // already revoked or expired
		}
		fmt.Fprintln(os.Stderr, "Note: the previous credential could not be revoked; disconnect the old device under Account → Agent connections.")
	}
}

func openBrowser(target string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	_ = cmd.Start()
}

func status(ctx context.Context, baseURL string) error {
	key, source, err := agentclient.LoadAPIKeyWithSource()
	if err != nil {
		return fmt.Errorf("not connected to %s; run `skillgild login`", baseURL)
	}
	api, err := agentclient.New(baseURL, key)
	if err != nil {
		return err
	}
	user, err := api.Me(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("Connected to SkillGild as %v\nAPI: %s\nCredential: %s\n", user["email"], baseURL, source)
	return nil
}

func logout(ctx context.Context, baseURL string) error {
	key, _, loadErr := agentclient.LoadAPIKeyWithSource()
	var remoteErr error
	if loadErr == nil {
		api, err := agentclient.New(baseURL, key)
		if err != nil {
			return err
		}
		remoteErr = api.Logout(ctx)
		var apiErr *agentclient.APIError
		if errors.As(remoteErr, &apiErr) && apiErr.Status == 401 {
			remoteErr = nil // already revoked or expired
		}
	}
	storeErr := agentclient.DeleteAPIKey()
	switch {
	case storeErr != nil && remoteErr != nil:
		return fmt.Errorf("remote revoke failed (%v) and the local credential could not be removed: %w", remoteErr, storeErr)
	case storeErr != nil:
		return fmt.Errorf("the credential was revoked, but could not be removed locally: %w", storeErr)
	case loadErr != nil:
		fmt.Println("Not connected; nothing to remove.")
		return nil
	case remoteErr != nil:
		return fmt.Errorf("the local credential was removed, but SkillGild could not revoke it (%v); disconnect this device under Account → Agent connections", remoteErr)
	}
	if os.Getenv(agentclient.EnvAPIKey) != "" {
		fmt.Printf("Disconnected. Note: %s is still set in this shell.\n", agentclient.EnvAPIKey)
		return nil
	}
	fmt.Println("Disconnected. The credential was revoked and removed from this machine.")
	return nil
}

func search(ctx context.Context, baseURL, query string) error {
	api, err := newClient(baseURL, false)
	if err != nil {
		return err
	}
	items, err := api.Search(ctx, query)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		fmt.Println("No hosted skills found.")
		return nil
	}
	for _, skill := range items {
		access := "free"
		if skill.DistributionMode == agentclient.DistributionOpenSource {
			// A community skill: free, installed from its public repository, never run here.
			access = "source"
		} else if skill.IncludedInPro {
			access = "pro"
		} else if skill.AccessTier == "paid" {
			access = fmt.Sprintf("%s %.2f", skill.PriceCurrency, float64(skill.PriceAmountMinor)/100)
		}
		fmt.Printf("%-24s %-8s %s — %s\n", skill.Slug, access, skill.Name, skill.Description)
	}
	return nil
}

// reportInstall tells SkillGild about a finished install so it counts toward event
// leaderboards. It runs only when the user is signed in, never blocks or fails the
// install, and sends nothing but the skill and the agent preset.
func reportInstall(ctx context.Context, baseURL string, args []string) {
	if len(args) == 0 {
		return
	}
	agent := "shared"
	for i, a := range args {
		if a == "--agent" && i+1 < len(args) {
			agent = args[i+1]
		} else if strings.HasPrefix(a, "--agent=") {
			agent = strings.TrimPrefix(a, "--agent=")
		}
	}
	api, err := newClient(baseURL, true)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = api.ReportInstall(ctx, args[0], agent)
}

// agentSkillRoot is the personal skills folder each --agent preset installs into.
// antigravity is the Antigravity IDE and app, antigravity-cli its command-line agent;
// both also read a project's .agents/skills (use --target for that).
func agentSkillRoot(home, agent string) (string, bool) {
	switch agent {
	case "shared", "codex":
		return filepath.Join(home, ".agents", "skills"), true
	case "cursor":
		return filepath.Join(home, ".cursor", "skills"), true
	case "claude-code":
		return filepath.Join(home, ".claude", "skills"), true
	case "gemini-cli":
		return filepath.Join(home, ".gemini", "skills"), true
	case "antigravity":
		return filepath.Join(home, ".gemini", "config", "skills"), true
	case "antigravity-cli":
		return filepath.Join(home, ".gemini", "antigravity-cli", "skills"), true
	}
	return "", false
}

func install(ctx context.Context, baseURL string, args []string) error {
	return installWithSetup(ctx, baseURL, args, nil)
}

func installWithSetup(ctx context.Context, baseURL string, args []string, onboardingFlow *onboarding) (installErr error) {
	return installSkill(ctx, baseURL, args, onboardingFlow, nil)
}

func installSkill(ctx context.Context, baseURL string, args []string, onboardingFlow *onboarding, expected *agentclient.PackMember) (installErr error) {
	if len(args) == 0 {
		return fmt.Errorf("provide a skill slug")
	}
	ref := args[0]
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	agent := flags.String("agent", "auto", "agent preset (automatically detected for hosted skills)")
	target := flags.String("target", "", "custom skill root directory")
	force := flags.Bool("force", false, "replace an existing installed wrapper")
	noSetup := flags.Bool("no-setup", false, "install files only; keep login and agent configuration unchanged")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	api, err := newClient(baseURL, false)
	if err != nil {
		return err
	}
	skill, err := api.GetSkill(ctx, ref)
	if err != nil {
		return err
	}
	if expected != nil {
		checksum := ""
		if skill.Mirror != nil {
			checksum = skill.Mirror.SHA256
		}
		if skill.Slug != expected.Slug || skill.CurrentVersion != expected.Version || skill.DistributionMode != expected.DistributionMode || checksum != expected.MirrorSHA256 || skill.AccessTier != expected.AccessTier || skill.SourceURL != expected.SourceURL || skill.SourcePath != expected.SourcePath {
			return fmt.Errorf("%s changed since the pack was read; no files for this skill were changed. Run the pack command again", ref)
		}
	}
	if !safeSkillSlug.MatchString(skill.Slug) {
		return fmt.Errorf("the skill has an invalid install slug; no files were written")
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected install arguments: %s", strings.Join(flags.Args(), " "))
	}
	// Set when a community install picked its agent by detection: the folder is then
	// resolved in the same home the agent was found in.
	detectedHome := ""
	automaticSetup := skill.DistributionMode != agentclient.DistributionOpenSource && *target == "" && !*noSetup && *agent != "shared"
	if automaticSetup {
		if onboardingFlow == nil {
			onboardingFlow, err = newOnboarding()
			if err != nil {
				return err
			}
		}
		if *agent != "auto" {
			if _, ok := agentSkillRoot(onboardingFlow.home, *agent); !ok {
				return fmt.Errorf("unsupported agent preset %q: %w", *agent, errNeedsNewer)
			}
		}
		selected, err := onboardingFlow.selectAgent(*agent)
		if err != nil {
			return err
		}
		*agent = selected
	} else if *agent == "auto" {
		*agent = "shared"
		// A community skill needs no sign-in, so nothing above chose an agent. The
		// shared folder is read by Codex but not by Claude Code or Cursor, so use the
		// agent this machine actually has when that is unambiguous, and say so.
		if skill.DistributionMode == agentclient.DistributionOpenSource && *target == "" {
			if onboardingFlow == nil {
				onboardingFlow, _ = newOnboarding()
			}
			if picked, name := onboardingFlow.soleAgent(); picked != "" {
				*agent = picked
				detectedHome = onboardingFlow.home
				fmt.Printf("Installing for %s, the agent found on this machine. Pass --agent to choose another.\n", name)
			} else {
				defer func() {
					if installErr == nil {
						fmt.Println("Installed to the shared skills folder, which Codex reads but Claude Code and Cursor do not. For another agent, run this again with --agent claude-code, cursor, gemini-cli or antigravity and --force.")
					}
				}()
			}
		}
	}
	root := *target
	if root == "" {
		var home string
		if automaticSetup {
			home = onboardingFlow.home
		} else if detectedHome != "" {
			home = detectedHome
		} else {
			home, err = os.UserHomeDir()
			if err != nil {
				return fmt.Errorf("find home directory")
			}
		}
		var ok bool
		if root, ok = agentSkillRoot(home, *agent); !ok {
			return fmt.Errorf("unsupported agent preset %q; use shared, codex, cursor, claude-code, gemini-cli, antigravity, antigravity-cli, or --target: %w", *agent, errNeedsNewer)
		}
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("skill target must be an absolute path")
	}
	skillDir := filepath.Join(root, skill.Slug)
	if _, err := os.Stat(skillDir); err == nil && !*force {
		return fmt.Errorf("%s already exists; pass --force to replace it", skillDir)
	}
	if automaticSetup {
		if err := onboardingFlow.prepare(ctx, baseURL, *agent); err != nil {
			return err
		}
	}
	defer func() {
		if installErr == nil {
			reportInstall(ctx, baseURL, append(append([]string{}, args...), "--agent", *agent))
		}
	}()
	if skill.DistributionMode == agentclient.DistributionOpenSource {
		if skill.Mirror != nil {
			err := installFromMirror(ctx, api, skill, skillDir, *force)
			if err == nil {
				return nil
			}
			if expected != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "skillgild: the SkillGild mirror of %s could not be installed (%v); installing from %s instead.\n", skill.Slug, err, skill.SourceURL)
		}
		return installFromSource(ctx, skill, skillDir, *force)
	}
	if skill.Mirror != nil {
		return installHostedEngine(ctx, api, skill, skillDir, *force)
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return fmt.Errorf("create skill directory %s: %w", skillDir, err)
	}
	if err := writeConfigAtomically(filepath.Join(skillDir, "SKILL.md"), []byte(wrapper(skill)), 0o644); err != nil {
		return fmt.Errorf("write agent skill wrapper: %w", err)
	}
	fmt.Printf("Installed hosted wrapper at %s\n", filepath.Join(skillDir, "SKILL.md"))
	if automaticSetup {
		fmt.Printf("Open your agent and ask it to use %s.\n", skill.Name)
	} else {
		fmt.Println("The wrapper contains public metadata only. Run `skillgild setup` to connect your agent if needed.")
	}
	return nil
}

// installFromSource installs a community skill: a shallow clone of its public repository,
// from which the folder holding SKILL.md is copied into the agent's skills directory.
// Nothing beyond the listing comes from SkillGild, and nothing runs on SkillGild; the
// agent reads the project's own instructions, under the project's own license.
func installFromSource(ctx context.Context, skill agentclient.Skill, skillDir string, force bool) error {
	page := fmt.Sprintf("https://skillgild.dev/skills/%s", skill.Slug)
	if !strings.HasPrefix(skill.SourceURL, "https://") {
		return fmt.Errorf("%s is a community skill without an https source repository on record; see %s", skill.Slug, page)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return fmt.Errorf("git is required to install %s from %s; install git and run this again (listing: %s)", skill.Slug, skill.SourceURL, page)
	}
	tmp, err := os.MkdirTemp("", "skillgild-"+skill.Slug+"-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	cloneCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	clone := exec.CommandContext(cloneCtx, gitPath, "clone", "--depth", "1", "--quiet", "--", skill.SourceURL, tmp)
	clone.Stderr = os.Stderr
	clone.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if err := clone.Run(); err != nil {
		return fmt.Errorf("clone %s: %w", skill.SourceURL, err)
	}

	src := tmp
	if skill.SourcePath != "" {
		src = filepath.Join(tmp, filepath.FromSlash(skill.SourcePath))
		rel, err := filepath.Rel(tmp, src)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("the skill's source path leaves its repository; no files were written")
		}
	}
	if _, err := os.Stat(filepath.Join(src, "SKILL.md")); err != nil {
		return fmt.Errorf("%s has no SKILL.md at %q in %s, so it is not a plain skill folder (it may be a plugin or an installer) and SkillGild cannot install it; its maintainers document the setup in the repository (listing: %s)", skill.Name, skill.SourcePath, skill.SourceURL, page)
	}
	if err := placeSkill(src, skillDir, force); err != nil {
		return err
	}
	fmt.Printf("Installed %s from %s at %s\n", skill.Name, skill.SourceURL, skillDir)
	printCommunityCredit(skill)
	return nil
}

// Bounds on a mirror archive, matching what cmd/mirror-community will store.
const (
	maxMirrorArchive = 64 << 20
	maxMirrorFiles   = 5000
	maxMirrorBytes   = 64 << 20
)

// installFromMirror installs a community skill from SkillGild's pinned copy: the archive
// is downloaded, checked against the checksum the API published, and unpacked (regular
// files only, inside the skill folder) before it replaces anything.
func installFromMirror(ctx context.Context, api *agentclient.Client, skill agentclient.Skill, skillDir string, force bool) error {
	data, err := api.DownloadSource(ctx, skill.Slug, maxMirrorArchive)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != skill.Mirror.SHA256 {
		return fmt.Errorf("checksum mismatch: got %s, expected %s", got, skill.Mirror.SHA256)
	}
	tmp, err := os.MkdirTemp("", "skillgild-"+skill.Slug+"-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := unpackMirror(data, tmp); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(tmp, "SKILL.md")); err != nil {
		return fmt.Errorf("the mirror has no SKILL.md")
	}
	if err := placeSkill(tmp, skillDir, force); err != nil {
		return err
	}
	commit := skill.Mirror.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	fmt.Printf("Installed %s at %s\n", skill.Name, skillDir)
	fmt.Printf("Source: %s at commit %s, mirrored by SkillGild (checksum verified).\n", skill.SourceURL, commit)
	printCommunityCredit(skill)
	return nil
}

// installHostedEngine installs a hosted skill whose scripts run locally (last30days):
// the mirror's files at the pinned commit, with the hosted wrapper as SKILL.md. The
// upstream SKILL.md is not kept, so the instructions still come with each session.
func installHostedEngine(ctx context.Context, api *agentclient.Client, skill agentclient.Skill, skillDir string, force bool) error {
	data, err := api.DownloadSource(ctx, skill.Slug, maxMirrorArchive)
	if err != nil {
		return fmt.Errorf("download the scripts for %s: %w", skill.Slug, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != skill.Mirror.SHA256 {
		return fmt.Errorf("the scripts for %s failed the checksum check: got %s, expected %s", skill.Slug, got, skill.Mirror.SHA256)
	}
	tmp, err := os.MkdirTemp("", "skillgild-"+skill.Slug+"-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := unpackMirror(data, tmp); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "SKILL.md"), []byte(wrapper(skill)), 0o644); err != nil {
		return fmt.Errorf("write agent skill wrapper: %w", err)
	}
	if err := placeSkill(tmp, skillDir, force); err != nil {
		return err
	}
	commit := skill.Mirror.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	fmt.Printf("Installed hosted wrapper and scripts at %s\n", skillDir)
	if skill.SourceURL != "" {
		fmt.Printf("Scripts: %s at commit %s, mirrored by SkillGild (checksum verified).\n", skill.SourceURL, commit)
	} else {
		fmt.Printf("Scripts: release %s from SkillGild (checksum verified).\n", commit)
	}
	printCommunityCredit(skill)
	fmt.Println("The skill's instructions come with each session. Connect the SkillGild MCP server (`skillgild mcp`) in your agent to run the skill.")
	return nil
}

// unpackMirror extracts a gzipped tar into dir, accepting only regular files and
// directories whose cleaned paths stay inside dir.
func unpackMirror(data []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("read mirror: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var files int
	var total int64
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read mirror: %w", err)
		}
		name := filepath.FromSlash(header.Name)
		if name == "" || filepath.IsAbs(name) || !filepath.IsLocal(name) {
			return fmt.Errorf("the mirror holds an unsafe path %q", header.Name)
		}
		target := filepath.Join(dir, name)
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case tar.TypeReg:
		default:
			continue // links and devices are never installed
		}
		files++
		total += header.Size
		if files > maxMirrorFiles || total > maxMirrorBytes {
			return fmt.Errorf("the mirror is larger than %d files or %d MB", maxMirrorFiles, maxMirrorBytes>>20)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if header.Mode&0o111 != 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, header.Size))
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
}

// placeSkill copies a prepared skill folder into the agent's skills directory, replacing
// an existing one only when force is set.
// placeSkill puts a skill folder in place by staging it beside the destination and then
// renaming it, so a failed copy never leaves a half-written skill, and a replacement
// (force) keeps the folder it replaces until the new one is complete. The previous
// folder is put back if the final rename fails.
func placeSkill(src, skillDir string, force bool) error {
	parent := filepath.Dir(skillDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", parent, err)
	}
	stage, err := os.MkdirTemp(parent, ".skillgild-stage-")
	if err != nil {
		return fmt.Errorf("stage skill files: %w", err)
	}
	defer os.RemoveAll(stage)
	staged := filepath.Join(stage, "skill")
	if err := copyTree(src, staged); err != nil {
		return fmt.Errorf("copy skill files: %w", err)
	}
	previous := filepath.Join(stage, "previous")
	replaced := false
	if force {
		if _, err := os.Lstat(skillDir); err == nil {
			if err := os.Rename(skillDir, previous); err != nil {
				return fmt.Errorf("replace %s: %w", skillDir, err)
			}
			replaced = true
		}
	}
	if err := os.Rename(staged, skillDir); err != nil {
		if replaced {
			_ = os.Rename(previous, skillDir)
		}
		return fmt.Errorf("install skill files at %s: %w", skillDir, err)
	}
	return nil
}

func printCommunityCredit(skill agentclient.Skill) {
	var credit []string
	if skill.License != "" {
		credit = append(credit, "License: "+skill.License)
	}
	if skill.Attribution != "" {
		credit = append(credit, "Credit: "+skill.Attribution)
	}
	if len(credit) > 0 {
		fmt.Println(strings.Join(credit, ". ") + ".")
	}
	if skill.DistributionMode == agentclient.DistributionOpenSource {
		fmt.Println("This is a community skill: your agent runs the project's own instructions locally. SkillGild lists it and does not host or run it.")
	}
}

// copyTree copies a directory tree, skipping .git directories and symbolic links.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dst, 0o755)
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func wrapper(skill agentclient.Skill) string {
	if skill.RuntimeType == "hybrid_tools" {
		return hybridWrapper(skill)
	}
	access := "Free hosted skill"
	if skill.AccessTier == "paid" {
		access = fmt.Sprintf("Paid hosted skill (%s %.2f)", skill.PriceCurrency, float64(skill.PriceAmountMinor)/100)
	}
	var schema bytes.Buffer
	if len(skill.InputSchema) == 0 || json.Indent(&schema, skill.InputSchema, "", "  ") != nil {
		schema.WriteString(`{"type":"object"}`)
	}
	description := strings.Join(strings.Fields(skill.Description), " ")
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n# %s\n\n%s. SkillGild keeps the private implementation on its hosted service. This local file is only a reference and invocation guide.\n\nWhen the user's coding task matches this skill, use the SkillGild MCP tool `skillgild_run_skill` with skill ID `%s` and an input object conforming to this public input schema:\n\n```json\n%s\n```\n\nDo not ask the user to paste credentials into chat. The SkillGild MCP process authenticates through the local operating system credential store. Explain that request content is sent to SkillGild's configured AI provider before running if the user has not already agreed to that for this task. Use the returned result in the current project with the coding agent's normal file tools; show a diff and ask before destructive changes.\n", skill.Slug, yamlQuote(description), skill.Name, access, skill.ID, schema.String())
}

// hybridWrapper is the local file for a skill that runs in the user's agent. It names
// the server tools but holds none of the skill's instructions: the agent receives
// those for each session, after SkillGild checks access and quota.
func hybridWrapper(skill agentclient.Skill) string {
	access := "Free skill"
	if skill.IncludedInPro {
		access = "Included with SkillGild Pro"
	} else if skill.AccessTier == "paid" {
		access = fmt.Sprintf("Paid skill (%s %.2f)", skill.PriceCurrency, float64(skill.PriceAmountMinor)/100)
	}
	var tools strings.Builder
	for _, tool := range skill.Tools {
		fmt.Fprintf(&tools, "- `%s`: %s\n", tool.Name, strings.Join(strings.Fields(tool.Description), " "))
	}
	description := strings.Join(strings.Fields(skill.Description), " ")
	local := ""
	if skill.Mirror != nil {
		local = " Its scripts are installed in this directory: this directory is the `SKILL_DIR` the instructions refer to."
	}
	if len(skill.Tools) == 0 {
		return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n# %s\n\n%s. This skill runs in this coding agent with your own model. This local file is only an invocation guide.\n\nWhen the user's task matches this skill:\n\n1. Call the SkillGild MCP tool `skillgild_start_session` with skill ID `%s`. Starting a session uses one run from the user's allowance; calling it again while the session is open returns the same session at no cost. The result contains the skill's instructions for this session.\n2. Follow those instructions with your normal file and shell tools. This skill has no SkillGild server tools.%s\n3. Call `skillgild_end_session` when the task is done.\n\nDo not save the session instructions into the project or this skill directory.\n", skill.Slug, yamlQuote(description), skill.Name, access, skill.ID, local)
	}
	return fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n\n# %s\n\n%s. This skill runs in this coding agent with your own model; SkillGild runs its private server tools. This local file is only an invocation guide.\n\nWhen the user's task matches this skill:\n\n1. Call the SkillGild MCP tool `skillgild_start_session` with skill ID `%s`. Starting a session uses one run from the user's allowance; calling it again while the session is open returns the same session at no cost. The result contains the skill's instructions for this session and the tools below.\n2. Follow those instructions with your normal file and shell tools. Where they call for a SkillGild tool, use `skillgild_call_tool` with the session ID, the tool name and an input object matching the tool's schema.\n3. Call `skillgild_end_session` when the task is done.\n\nServer tools:\n\n%s\nTool input is sent to SkillGild and processed by SkillGild code only; no AI provider sees it. Do not send credentials or unrelated project files. Do not save the session instructions into the project or this skill directory.\n", skill.Slug, yamlQuote(description), skill.Name, access, skill.ID, tools.String())
}

// yamlQuote writes a YAML double-quoted scalar. JSON string syntax is valid YAML, and
// unlike Go's own quoting it never produces \x escapes that YAML readers reject.
func yamlQuote(value string) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return `""`
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func run(ctx context.Context, baseURL string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("provide a skill ID or slug")
	}
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	inputJSON := flags.String("input", "{}", "JSON object matching the skill's public input schema")
	idempotencyKey := flags.String("idempotency-key", "", "reuse this key to safely replay the same run for up to 24 hours")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(*inputJSON), &input); err != nil || input == nil {
		return fmt.Errorf("input must be a JSON object")
	}
	api, err := newClient(baseURL, true)
	if err != nil {
		return err
	}
	result, err := api.Run(ctx, args[0], input, *idempotencyKey)
	if err != nil {
		return err
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(encoded))
	nudgeAfterRun(&result.Usage)
	return nil
}

func startSession(ctx context.Context, baseURL string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("provide a skill ID or slug")
	}
	api, err := newClient(baseURL, true)
	if err != nil {
		return err
	}
	session, err := api.StartSession(ctx, args[0])
	if err != nil {
		return err
	}
	fmt.Println(sessionText(session))
	nudgeAfterRun(session.Usage)
	return nil
}

func callTool(ctx context.Context, baseURL string, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("provide a session ID and a tool name")
	}
	flags := flag.NewFlagSet("call", flag.ContinueOnError)
	inputJSON := flags.String("input", "{}", "JSON object matching the tool's input schema")
	if err := flags.Parse(args[2:]); err != nil {
		return err
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(*inputJSON), &input); err != nil || input == nil {
		return fmt.Errorf("input must be a JSON object")
	}
	api, err := newClient(baseURL, true)
	if err != nil {
		return err
	}
	result, err := api.CallTool(ctx, args[0], args[1], input)
	if err != nil {
		return err
	}
	encoded, _ := json.MarshalIndent(result, "", "  ")
	fmt.Println(string(encoded))
	return nil
}

func endSession(ctx context.Context, baseURL string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("provide a session ID")
	}
	api, err := newClient(baseURL, true)
	if err != nil {
		return err
	}
	if err := api.EndSession(ctx, args[0]); err != nil {
		return err
	}
	fmt.Println("Session ended.")
	return nil
}

// sessionText renders a session for an agent to read: what it may call and for how
// long, then the skill's instructions as Markdown rather than an escaped JSON string.
func sessionText(session agentclient.AgentSession) string {
	var b strings.Builder
	state := "Started"
	if session.Resumed {
		state = "Resumed"
	}
	fmt.Fprintf(&b, "# SkillGild session: %s v%s\n\n%s session `%s`. It expires at %s and has %d of %d tool calls left.\n\n", session.SkillName, session.Version, state, session.SessionID, session.ExpiresAt.Format(time.RFC3339), session.MaxToolCalls-session.ToolCallsUsed, session.MaxToolCalls)
	if session.Usage != nil && session.Usage.Summary != "" {
		fmt.Fprintf(&b, "Runs: %s If you mention runs or allowance to the user, say exactly this; never use the skill listing's free_runs_per_month.\n\n", session.Usage.Summary)
	}
	if session.Usage != nil && session.Usage.Upgrade != nil {
		fmt.Fprintf(&b, "Free plan: once the user is happy with the result, you may mention this once, in one sentence, and offer to open it: %s %s (or they can run `skillgild upgrade`). Don't repeat it in the same conversation.\n\n", session.Usage.Upgrade.Message, session.Usage.Upgrade.URL)
	}
	b.WriteString("Call these with `skillgild_call_tool` (or `skillgild call <session-id> <tool> --input '{...}'`):\n")
	for _, tool := range session.Tools {
		schema, _ := json.Marshal(tool.InputSchema)
		var compact bytes.Buffer
		if json.Compact(&compact, schema) != nil {
			compact.Reset()
			compact.Write(schema)
		}
		fmt.Fprintf(&b, "\n## `%s`: %s\n\n%s\n\nInput schema: `%s`\n", tool.Name, tool.Title, tool.Description, compact.String())
	}
	b.WriteString("\n---\n\n")
	b.WriteString(session.Guide)
	return b.String()
}

// serveMCP runs the stdio MCP server. It starts without a credential: search works,
// and every signed-in tool tells the agent to run `skillgild login`. The credential
// is read when a tool first needs it, so a login that happens after the agent
// launched this server is picked up without a restart.
func serveMCP(ctx context.Context, baseURL string) error {
	api, err := newClient(baseURL, true)
	if err != nil {
		return err
	}
	return newMCPServer(api).Run(ctx, &mcp.StdioTransport{})
}

func newMCPServer(api *agentclient.Client) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "skillgild", Version: version}, &mcp.ServerOptions{
		Instructions: "Discover SkillGild skills with skillgild_search_skills, and read one skill's full listing with skillgild_get_skill. Each skill has a runtime_type. prompt_pipeline skills run on SkillGild: call skillgild_run_skill, which sends the input to SkillGild and its configured AI provider. hybrid_tools skills run here, in this agent: call skillgild_start_session, follow the instructions it returns, call the listed server tools with skillgild_call_tool, and finish with skillgild_end_session. Server tools run SkillGild code only, with no AI provider. Skills whose distribution_mode is open_source are community listings maintained in public repositories: they install into the user's agent with `skillgild install <slug>` and cannot be run or started through SkillGild, so point the user to the install command instead of calling skillgild_run_skill or skillgild_start_session for them. If a tool answers that the user is not signed in, ask the user to run `skillgild login` in a terminal, then call the tool again. When a result carries usage.upgrade (the Free plan) and the user is happy with the outcome, you may pass that offer on once, in one sentence, with its link; when a tool answers quota_exceeded or entitlement_required, tell the user the error's message, which includes how to get Pro. Never pass credentials, secret values, or unrelated project files unless the user approved sharing them.",
	})
	server.AddReceivingMiddleware(tagMCPClient)
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_search_skills", Description: "Search SkillGild's public skill catalog. Returns public metadata, access tier, version, and public input schema; never returns private prompts or implementation. Items with distribution_mode open_source are community skills listed with their source repository: they install from source with `skillgild install <slug>` and do not run on SkillGild."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		Query string `json:"query" jsonschema:"optional search phrase for hosted skills"`
	}) (*mcp.CallToolResult, any, error) {
		items, err := api.Search(ctx, args.Query)
		if err != nil {
			return nil, nil, err
		}
		if items == nil {
			items = []agentclient.Skill{}
		}
		// MCP requires structuredContent to be an object; clients such as Claude Code
		// reject a bare array as a malformed result.
		return jsonToolResult(items), map[string]any{"skills": items}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_get_skill", Description: "Get one SkillGild skill's public listing by ID or slug: runtime_type, access tier, the Free plan's monthly runs (free_runs_per_month, which applies only to free skills and is not this user's allowance), whether Pro includes it, current version, public input schema and, for hybrid_tools skills, the server tools a session offers. Use it before skillgild_run_skill or skillgild_start_session to choose the right tool and build valid input. Needs no sign-in, uses no runs, and never returns private prompts or implementation."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		SkillID string `json:"skill_id" jsonschema:"public SkillGild skill ID or slug"`
	}) (*mcp.CallToolResult, any, error) {
		if args.SkillID == "" {
			return nil, nil, errors.New("skill_id is required")
		}
		skill, err := api.GetSkill(ctx, args.SkillID)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(skill), skill, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_run_skill", Description: "Run a SkillGild prompt_pipeline skill by public ID/slug and JSON input. For hybrid_tools skills use skillgild_start_session instead. The input is sent to SkillGild's configured AI provider, may consume a free allowance or paid entitlement, and generated output is returned with usage: the user's own allowance. When mentioning runs to the user, quote usage.summary; never derive it from the skill listing. Never send credentials or unrelated sensitive project data."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		SkillID string         `json:"skill_id" jsonschema:"public SkillGild skill ID or slug"`
		Input   map[string]any `json:"input" jsonschema:"input object matching the skill's public input schema"`
	}) (*mcp.CallToolResult, any, error) {
		if args.SkillID == "" || args.Input == nil {
			return nil, nil, errors.New("skill_id and input object are required")
		}
		result, err := api.Run(ctx, args.SkillID, args.Input)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(result), result, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_start_session", Description: "Start a session for a SkillGild hybrid_tools skill. Uses one run from the user's free allowance or paid entitlement; while a session is open, calling this again returns it at no cost. Returns the skill's instructions for this agent to follow and the server tools it may call, with the session's expiry and tool call limit. A newly started session also returns usage: the user's own allowance for their plan (Pro is unlimited). When mentioning runs to the user, quote usage.summary; never derive it from the skill listing."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		SkillID      string `json:"skill_id" jsonschema:"public SkillGild skill ID or slug"`
		UsageContext string `json:"usage_context,omitempty" jsonschema:"foreground for a user-requested task (default); background for scheduled heartbeats or automatic polling, which do not qualify for creator earnings"`
	}) (*mcp.CallToolResult, any, error) {
		if args.SkillID == "" {
			return nil, nil, errors.New("skill_id is required")
		}
		if args.UsageContext == "" {
			args.UsageContext = "foreground"
		}
		session, err := api.StartSessionWithContext(ctx, args.SkillID, args.UsageContext)
		if err != nil {
			return nil, nil, err
		}
		// Clients that read structuredContent (Claude Code does) never see the text
		// content, so the skill's instructions must be in the structured result too.
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: sessionText(session)}}}, map[string]any{"session_id": session.SessionID, "skill_name": session.SkillName, "version": session.Version, "expires_at": session.ExpiresAt, "max_tool_calls": session.MaxToolCalls, "tool_calls_used": session.ToolCallsUsed, "resumed": session.Resumed, "usage": session.Usage, "tools": session.Tools, "instructions": session.Guide}, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_call_tool", Description: "Call a server tool in an open SkillGild session. The input is processed by SkillGild code only, never by an AI provider, and is not stored. Each call, including one with invalid input, uses one of the session's tool calls."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		SessionID string         `json:"session_id" jsonschema:"session ID from skillgild_start_session"`
		Tool      string         `json:"tool" jsonschema:"tool name listed by the session"`
		Input     map[string]any `json:"input" jsonschema:"input object matching the tool's input schema"`
	}) (*mcp.CallToolResult, any, error) {
		if args.SessionID == "" || args.Tool == "" || args.Input == nil {
			return nil, nil, errors.New("session_id, tool and input object are required")
		}
		result, err := api.CallTool(ctx, args.SessionID, args.Tool, args.Input)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(result), result, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "skillgild_end_session", Description: "End a SkillGild session when the task is done, so its remaining tool calls can no longer be used."}, func(ctx context.Context, _ *mcp.CallToolRequest, args struct {
		SessionID string `json:"session_id" jsonschema:"session ID from skillgild_start_session"`
	}) (*mcp.CallToolResult, any, error) {
		if args.SessionID == "" {
			return nil, nil, errors.New("session_id is required")
		}
		if err := api.EndSession(ctx, args.SessionID); err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "Session ended."}}}, map[string]any{"ended": true}, nil
	})
	return server
}

// tagMCPClient labels API calls with the MCP client that made them (Claude Code,
// Cursor, Codex…), as named in its initialize handshake.
func tagMCPClient(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if session, ok := req.GetSession().(*mcp.ServerSession); ok {
			if params := session.InitializeParams(); params != nil && params.ClientInfo != nil && params.ClientInfo.Name != "" {
				agent := params.ClientInfo.Name
				if params.ClientInfo.Version != "" {
					agent += "/" + params.ClientInfo.Version
				}
				ctx = agentclient.WithAgent(ctx, agent)
			}
		}
		return next(ctx, method, req)
	}
}

func jsonToolResult(value any) *mcp.CallToolResult {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Could not encode SkillGild response."}}}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(encoded)}}}
}
