//go:build loadtest

package scenario

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The containers of the load test (docs/LOADTEST.md, 4): the images of
// docker-compose.yml, names prefixed hb-load-, loopback ports.
const (
	PGContainer   = "hb-load-pg"
	MQTTContainer = "hb-load-mqtt"
	PGImage       = "postgres:18.7-alpine"
	MQTTImage     = "eclipse-mosquitto:2.1.4-alpine"
	label         = "homebot-loadtest=1"
)

// mosquittoConf is the broker's configuration of docker-compose.yml, with
// $SYS published every 5 s for the measurements.
const mosquittoConf = `listener 1883
allow_anonymous false
plugin /usr/lib/mosquitto_dynamic_security.so
plugin_opt_config_file /mosquitto/data/dynamic-security.json
plugin_opt_password_init_file /mosquitto/data/admin
persistence true
persistence_location /mosquitto/data/
sys_interval 5
log_dest stdout
log_type error
log_type warning
log_type notice
`

// mosquittoStart is the start-up of the mqtt service of docker-compose.yml:
// the admin's password made once and copied for the bot. The admin
// directory is a bind mount of the host here, where chown and chmod may
// not apply, so their failure is tolerated and an earlier copy removed
// first.
const mosquittoStart = `set -e
umask 077
[ -s /mosquitto/data/admin ] || head -c 18 /dev/urandom | base64 | tr '+/' '-_' > /mosquitto/data/admin
chown -R mosquitto:mosquitto /mosquitto/data
rm -f /mosquitto/admin/password
cp /mosquitto/data/admin /mosquitto/admin/password
chown 10001 /mosquitto/admin/password || true
chmod 0400 /mosquitto/admin/password || true
exec mosquitto -c /mosquitto/config/mosquitto.conf
`

func docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	s := strings.TrimSpace(out.String())
	if err != nil {
		return s, fmt.Errorf("docker %s: %w: %s", strings.Join(args[:min(2, len(args))], " "), err, s)
	}
	return s, nil
}

// DockerOK tells whether Docker answers.
func DockerOK(ctx context.Context) error {
	_, err := docker(ctx, "version", "--format", "{{.Server.Version}}")
	return err
}

// ContainersUp starts the database and the broker.
func ContainersUp(ctx context.Context, c *Config) error {
	if _, err := docker(ctx, "run", "-d", "--name", PGContainer, "--label", label,
		"-e", "POSTGRES_USER=homebot", "-e", "POSTGRES_PASSWORD=homebot", "-e", "POSTGRES_DB=homebot",
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", c.PGPort), PGImage,
		"-c", "shared_preload_libraries=pg_stat_statements", "-c", "max_connections=200"); err != nil {
		return err
	}
	confDir := filepath.Join(c.Work, "mqtt", "config")
	adminDir := filepath.Join(c.Work, "mqtt", "admin")
	for _, d := range []string{confDir, adminDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(confDir, "mosquitto.conf"), []byte(mosquittoConf), 0o644); err != nil {
		return err
	}
	if _, err := docker(ctx, "run", "-d", "--name", MQTTContainer, "--label", label,
		"-p", fmt.Sprintf("127.0.0.1:%d:1883", c.MQTTPort),
		"-v", confDir+":/mosquitto/config:ro", "-v", adminDir+":/mosquitto/admin",
		MQTTImage, "sh", "-c", mosquittoStart); err != nil {
		return err
	}
	// Wait for both.
	deadline := time.Now().Add(3 * time.Minute)
	for {
		_, perr := docker(ctx, "exec", PGContainer, "pg_isready", "-U", "homebot", "-d", "homebot")
		_, ferr := os.Stat(c.AdminFile())
		conn, merr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", c.MQTTPort), time.Second)
		if conn != nil {
			conn.Close()
		}
		if perr == nil && ferr == nil && merr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("containers not ready: pg=%v admin=%v mqtt=%v", perr, ferr, merr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// ContainersDown stops and removes the containers of the load test (and
// their anonymous volumes); nothing else is touched.
func ContainersDown(ctx context.Context) error {
	var errs []error
	for _, n := range []string{PGContainer, MQTTContainer} {
		if out, err := docker(ctx, "rm", "-f", "-v", n); err != nil && !strings.Contains(out, "No such container") {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// AdminFile is the copy of the broker admin's password for the bot.
func (c *Config) AdminFile() string { return filepath.Join(c.Work, "mqtt", "admin", "password") }

// DSN is the database of the load test.
func (c *Config) DSN() string {
	return fmt.Sprintf("postgres://homebot:homebot@127.0.0.1:%d/homebot?sslmode=disable", c.PGPort)
}

// botToken is the stand-in's token; it never leaves the machine.
const botToken = "1000000001:LOADTESTloadtestLOADTESTloadtest00"

// Bot is the bot process.
type Bot struct {
	c       *Config
	binary  string
	logPath string
	env     []string

	mu      sync.Mutex
	cmd     *exec.Cmd
	exited  chan struct{}
	starts  []time.Time
	crashes int
}

// BuildBot builds the bot with the loadtest tag into the work directory.
func BuildBot(ctx context.Context, c *Config) (string, error) {
	bin := filepath.Join(c.Work, "homebot-loadtest.exe")
	cmd := exec.CommandContext(ctx, "go", "build", "-tags", "loadtest", "-o", bin, "./cmd/bot")
	cmd.Dir = c.Repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build the bot: %w: %s", err, out)
	}
	return bin, nil
}

// NewBot prepares the bot process with env (KEY=value) on top of the
// harness's environment.
func NewBot(c *Config, binary string, env []string) *Bot {
	base := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "TELEGRAM_BOT_TOKEN", "MQTT_ADMIN_FILE", "MQTT_PORT":
			continue
		}
		if strings.HasPrefix(strings.ToUpper(k), "HOMEBOT_") {
			continue
		}
		base = append(base, kv)
	}
	return &Bot{c: c, binary: binary, logPath: filepath.Join(c.Out, "bot.log"),
		env: append(append(base, "TELEGRAM_BOT_TOKEN="+botToken), env...)}
}

// Start starts the bot (its output appended to bot.log).
func (b *Bot) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd != nil {
		return errors.New("bot: already running")
	}
	f, err := os.OpenFile(b.logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	fmt.Fprintf(f, "### loadtest: bot started %s\n", time.Now().Format(time.RFC3339Nano))
	cmd := exec.Command(b.binary, "-settings", filepath.Join(b.c.Work, "bot", "settings.json"), "-web-addr", b.c.WebAddr)
	cmd.Env = b.env
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		f.Close()
		return err
	}
	b.cmd = cmd
	b.exited = make(chan struct{})
	b.starts = append(b.starts, time.Now())
	exited := b.exited
	go func() {
		err := cmd.Wait()
		f.Close()
		b.mu.Lock()
		if b.cmd == cmd {
			b.cmd = nil
			if err != nil {
				b.crashes++
			}
		}
		b.mu.Unlock()
		close(exited)
	}()
	return nil
}

// Kill kills the bot (Windows has no SIGTERM for another process: every
// stop of the harness is a kill) and waits for it to exit.
func (b *Bot) Kill() {
	b.mu.Lock()
	cmd, exited := b.cmd, b.exited
	b.cmd = nil
	b.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = cmd.Process.Kill()
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
	}
}

// PID is the process id of the running bot (0: none).
func (b *Bot) PID() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd == nil || b.cmd.Process == nil {
		return 0
	}
	return b.cmd.Process.Pid
}

// Running tells whether the bot runs.
func (b *Bot) Running() bool { return b.PID() != 0 }

// Crashes is how many times the bot exited by itself with an error.
func (b *Bot) Crashes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.crashes
}

// LogPath is the bot's log.
func (b *Bot) LogPath() string { return b.logPath }

// LogSize is the size of the log now (an offset for WaitLog).
func (b *Bot) LogSize() int64 {
	st, err := os.Stat(b.logPath)
	if err != nil {
		return 0
	}
	return st.Size()
}

// WaitLog waits until a line containing s appears after offset.
func (b *Bot) WaitLog(ctx context.Context, offset int64, s string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if f, err := os.Open(b.logPath); err == nil {
			if _, err := f.Seek(offset, io.SeekStart); err == nil {
				sc := bufio.NewScanner(f)
				sc.Buffer(make([]byte, 1<<20), 1<<20)
				for sc.Scan() {
					if strings.Contains(sc.Text(), s) {
						f.Close()
						return nil
					}
				}
			}
			f.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bot log: %q did not appear within %s", s, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// WaitDebug waits until the debug listener answers.
func (b *Bot) WaitDebug(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		resp, err := http.Get("http://" + b.c.DebugAddr + "/debug/vars")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the bot's debug listener did not answer within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// portFree tells whether addr can be listened on.
func portFree(network, addr string) error {
	if network == "udp" {
		c, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return err
		}
		return c.Close()
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return l.Close()
}

func itoa(i int) string { return strconv.Itoa(i) }
