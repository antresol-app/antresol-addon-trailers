package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// stallAfter: a fetch whose files do not grow for this long (no first
	// byte, a stuck download or merge) is stopped. Longer than
	// socketTimeout: the tool tries again after one dead connection.
	stallAfter    = 45 * time.Second
	socketTimeout = 30 * time.Second
	// updateLimit bounds the tool's self-update.
	updateLimit = 2 * time.Minute
	// killAfter is the time a stopped command has to end by itself: the
	// standalone tool then removes what it unpacked.
	killAfter = 3 * time.Second
	// waitDelay is how long a command's output may stay open after the stop
	// or after its end: longer than killAfter, which closes it.
	waitDelay = killAfter + 2*time.Second
	// maxFileSize caps one trailer.
	maxFileSize = "400M"
	// maxErrorText caps what a failed fetch's error says of the tool's
	// output.
	maxErrorText = 300
)

// format is the tool's format choice: H.264 video up to height with AAC
// audio, merged into an MP4, else the best single MP4.
func format(height int) string {
	return "bv*[height<=" + strconv.Itoa(height) + "][vcodec^=avc1]+ba[ext=m4a]/b[ext=mp4]"
}

// YtDlp fetches with yt-dlp: Bundled is the binary the release ships, and
// the copy in ToolsDir (updated daily) is used while it works.
type YtDlp struct {
	Bundled, ToolsDir string
	// TmpDir holds a temp folder for each command that runs ("" = the
	// system's temp folder).
	TmpDir string
	// FFmpeg is the ffmpeg the tool merges with ("" = from PATH).
	FFmpeg func() string
	// Run runs a command (nil: cmd.Run; tests).
	Run func(*exec.Cmd) error
	// Stall overrides stallAfter (tests).
	Stall time.Duration

	cur atomic.Value // string: the binary fetches use now
	upd sync.Mutex
}

func (y *YtDlp) copyPath() string { return filepath.Join(y.ToolsDir, "yt-dlp") }

// Current is the binary fetches use now: the updated copy once it has
// answered --version, else the bundled one.
func (y *YtDlp) Current() string {
	if v, _ := y.cur.Load().(string); v != "" {
		return v
	}
	return y.Bundled
}

// inherited are the variables a command gets from the addon's environment,
// beside the LC_* ones. Everything else stays with the addon, the core's token
// and key first of all: the updated tool is code fetched from the net.
var inherited = []string{
	"PATH", "HOME", "USER", "LOGNAME", "TZ", "ZONEINFO", "LANG", "LANGUAGE", "XDG_CACHE_HOME", "LD_LIBRARY_PATH", "SSL_CERT_FILE", "SSL_CERT_DIR",
	"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy",
}

// childEnv is the environment of the tool's commands, without TMPDIR.
func childEnv() []string {
	var env []string
	locale := false
	for _, kv := range os.Environ() {
		name, value, _ := strings.Cut(kv, "=")
		if value == "" || !slices.Contains(inherited, name) && !strings.HasPrefix(name, "LC_") {
			continue
		}
		locale = locale || name == "LANG" || name == "LC_ALL"
		env = append(env, kv)
	}
	if !locale {
		// without a locale file names outside ASCII fail
		env = append(env, "LANG=C.UTF-8")
	}
	return env
}

// run runs cmd with a temp folder of its own, removed after it, and in a
// process group of its own (the standalone tool is a launcher whose child
// does the work, and ffmpeg its child in turn). The end of cmd's context asks
// the group to stop, and kills it killAfter later; nothing of the group is
// left when run returns.
func (y *YtDlp) run(cmd *exec.Cmd) error {
	if y.TmpDir != "" {
		if err := os.MkdirAll(y.TmpDir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(y.TmpDir, "run-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	cmd.Env = append(childEnv(), "TMPDIR="+tmp)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var kill *time.Timer
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		kill = time.AfterFunc(killAfter, func() { syscall.Kill(group, syscall.SIGKILL) })
		err := syscall.Kill(group, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = waitDelay
	if y.Run != nil {
		return y.Run(cmd)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = cmd.Wait()
	if kill != nil {
		kill.Stop()
	}
	// what outlived the command must not keep writing
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // it ended well; a child of it held the output open
	}
	return err
}

// Fetch writes the video at url to dst, at the lowest priority. Its error is
// a permanentError when the tool says that the video cannot be had.
func (y *YtDlp) Fetch(ctx context.Context, url, dst string, maxHeight int) error {
	ff := ""
	if y.FFmpeg != nil {
		ff = y.FFmpeg()
	}
	if ff == "" {
		ff = "ffmpeg"
	}
	if p, err := exec.LookPath(ff); err == nil {
		ff = p
	}
	dir := filepath.Dir(dst)
	base := strings.TrimSuffix(filepath.Base(dst), filepath.Ext(dst))
	args := []string{"--ignore-config", "--no-plugin-dirs", "--no-playlist", "--no-progress", "--quiet", "--no-warnings",
		// the file's time is when it was fetched: the cache's clock
		"--no-mtime", "--no-part", "--socket-timeout", strconv.Itoa(int(socketTimeout.Seconds())), "--max-filesize", maxFileSize,
		"-f", format(maxHeight), "--merge-output-format", "mp4", "--ffmpeg-location", ff,
		"-o", filepath.Join(dir, base+".%(ext)s"), "--", url}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stall := y.Stall
	if stall <= 0 {
		stall = stallAfter
	}
	stalled := watchGrowth(ctx, dir, stall, cancel)
	var stderr strings.Builder
	cmd := lowPriority(exec.CommandContext(ctx, y.Current(), args...))
	cmd.Stderr = &capped{w: &stderr, n: 4096}
	cmd.Dir = dir
	if err := y.run(cmd); err != nil {
		if stalled.Load() {
			return fmt.Errorf("yt-dlp: no progress for %s", stall)
		}
		line := errorLine(stderr.String())
		err = fmt.Errorf("yt-dlp: %w: %s", err, line)
		if noVideo(line) {
			err = permanentError{err}
		}
		return err
	}
	if out := filepath.Join(dir, base+".mp4"); out != dst {
		return os.Rename(out, dst)
	}
	return nil
}

// permanentError is a failure that a later try will not cure.
type permanentError struct{ error }

// permanent are the marks, in lower case, of an ERROR: line about a video
// that cannot be had: not there, removed, closed to this country or to
// viewers who are not signed in.
var permanent = []string{
	"video unavailable", "video is unavailable", "video isn't available", "video is not available", "no longer available",
	"has been removed", "has been terminated", "does not exist", "in your country",
	"private video", "video is private", "confirm your age", "age-restricted", "members-only",
}

// transient are the marks of the site refusing this server for now: they are
// said of an unavailable video too, and win over permanent.
var transient = []string{"try again later", "rate-limited"}

// noVideo: the tool's error line says that the video cannot be had.
func noVideo(line string) bool {
	// the site writes its apostrophes both ways
	line = strings.ToLower(strings.ReplaceAll(line, "’", "'"))
	has := func(mark string) bool { return strings.Contains(line, mark) }
	return strings.HasPrefix(line, "error:") && slices.ContainsFunc(permanent, has) && !slices.ContainsFunc(transient, has)
}

// errorLine is what the tool's error output says in a fetch's error: its
// first ERROR: line, else its first line that says anything, at most
// maxErrorText bytes (and a «…» when cut). A video that is not available in
// the viewer's country makes the tool list every country it is available in,
// after the ERROR: line or at its end; that list is no use in a log.
func errorLine(output string) string {
	first := ""
	for line := range strings.Lines(output) {
		switch line = strings.TrimSpace(line); {
		case line == "":
		case strings.HasPrefix(line, "ERROR:"):
			return capText(line, maxErrorText)
		case first == "":
			first = line
		}
	}
	return capText(first, maxErrorText)
}

// capText is s cut to at most n bytes, at a character's start, with «…» in
// place of what is cut.
func capText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// watchGrowth cancels (and sets the flag) once the files in dir have not
// grown for stall, until ctx ends.
func watchGrowth(ctx context.Context, dir string, stall time.Duration, cancel func()) *atomic.Bool {
	var stalled atomic.Bool
	go func() {
		tick := time.NewTicker(min(stall/4, 2*time.Second))
		defer tick.Stop()
		last, since := int64(-1), time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if n := dirSize(dir); n != last {
				last, since = n, time.Now()
			} else if time.Since(since) >= stall {
				stalled.Store(true)
				cancel()
				return
			}
		}
	}()
	return &stalled
}

func dirSize(dir string) int64 {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range ents {
		if info, err := e.Info(); err == nil {
			n += info.Size()
		}
	}
	return n
}

// Loop updates the tool at start and daily until ctx ends.
func (y *YtDlp) Loop(ctx context.Context) {
	tick := time.NewTicker(24 * time.Hour)
	defer tick.Stop()
	for {
		y.Update(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Update refreshes the copy in ToolsDir (sites break old versions often):
// made from the bundled one when missing or older, then yt-dlp -U; fetches
// use it while it answers --version, else the bundled one. The release pins
// and checks only the bundled binary: the copy is whatever yt-dlp's own
// updater fetched, run with the addon's rights (a decision, see README).
func (y *YtDlp) Update(ctx context.Context) {
	y.upd.Lock()
	defer y.upd.Unlock()
	cp := y.copyPath()
	if err := os.MkdirAll(y.ToolsDir, 0o755); err != nil {
		log.Printf("trailers: tools dir: %v", err)
		return
	}
	bundledV, copyV := y.version(ctx, y.Bundled), y.version(ctx, cp)
	// versions are dates (2026.10.26): a later one sorts after
	if copyV == "" || (bundledV != "" && bundledV > copyV) {
		if err := copyFile(y.Bundled, cp); err != nil {
			log.Printf("trailers: copy yt-dlp: %v", err)
			y.cur.Store(y.Bundled)
			return
		}
	}
	uctx, cancel := context.WithTimeout(ctx, updateLimit)
	var out strings.Builder
	cmd := lowPriority(exec.CommandContext(uctx, cp, "--ignore-config", "--no-plugin-dirs", "-U"))
	w := &capped{w: &out, n: 4096}
	cmd.Stdout, cmd.Stderr = w, w
	if err := y.run(cmd); err != nil {
		log.Printf("trailers: yt-dlp -U: %v: %s", err, strings.TrimSpace(out.String()))
	}
	cancel()
	if y.version(ctx, cp) != "" {
		y.cur.Store(cp)
		return
	}
	// a broken update: the bundled one now, a fresh copy next time
	os.Remove(cp)
	y.cur.Store(y.Bundled)
}

// version is what tool --version prints ("" when it does not run).
func (y *YtDlp) version(ctx context.Context, tool string) string {
	if st, err := os.Stat(tool); err != nil || st.IsDir() {
		return ""
	}
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out strings.Builder
	cmd := exec.CommandContext(vctx, tool, "--ignore-config", "--no-plugin-dirs", "--version")
	cmd.Stdout = &capped{w: &out, n: 256}
	if err := y.run(cmd); err != nil {
		return ""
	}
	return strings.TrimSpace(out.String())
}

// lowPriority runs cmd under nice -n 19 and ionice -c 3 where they exist.
func lowPriority(cmd *exec.Cmd) *exec.Cmd {
	args := cmd.Args
	if nice, err := exec.LookPath("nice"); err == nil {
		args = append([]string{nice, "-n", "19"}, args...)
	}
	if ionice, err := exec.LookPath("ionice"); err == nil {
		args = append([]string{ionice, "-c", "3"}, args...)
	}
	if len(args) != len(cmd.Args) {
		cmd.Path, cmd.Args = args[0], args
	}
	return cmd
}

// copyFile copies the executable from to to, through a temp name.
func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := to + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, to)
}

// capped keeps the first n bytes written to it.
type capped struct {
	w interface{ Write([]byte) (int, error) }
	n int
}

func (c *capped) Write(p []byte) (int, error) {
	if c.n > 0 {
		k := min(len(p), c.n)
		c.w.Write(p[:k])
		c.n -= k
	}
	return len(p), nil
}
