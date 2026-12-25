// Package ssh provides a rig protocol implementation for SSH connections.
package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k0sproject/rig/v2/homedir"
	"github.com/k0sproject/rig/v2/log"
	"github.com/k0sproject/rig/v2/protocol"
	"github.com/k0sproject/rig/v2/protocol/ssh/agent"
	"github.com/k0sproject/rig/v2/protocol/ssh/hostkey"
	"github.com/k0sproject/rig/v2/sshconfig"
	ssh "golang.org/x/crypto/ssh"
	cryptoagent "golang.org/x/crypto/ssh/agent"
	"golang.org/x/term"
)

const (
	dialTCP4      = "tcp4"
	dialTCP6      = "tcp6"
	sshConfigNone = "none"
)

var (
	errNotConnected   = errors.New("not connected")
	errNotRegularFile = errors.New("not a regular file")
)

// isAuthError reports whether err is the handshake failure golang.org/x/crypto/ssh
// returns once every configured authentication method has been refused by the
// remote. The library returns an untyped formatted error, so this matches by
// substring on the message it builds in client_auth.go:
//
//	"ssh: unable to authenticate, attempted methods [...], no supported methods remain"
//
// Only a rejection by the remote counts. Failing to assemble any usable
// authentication method locally is a configuration fault and stays
// protocol.ErrNonRetryable.
func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "ssh: unable to authenticate")
}

// classifyHandshakeError describes a failed SSH handshake with the sentinel that
// fits it, prefixed with the stage that produced it.
//
// A host key mismatch is a security decision that will not come out differently
// on the next attempt, so it is non-retryable. A credential rejection is the
// remote's answer and may clear once it finishes provisioning, so it is tagged
// but left retryable. Everything else is returned with only the stage prefix.
func classifyHandshakeError(err error, stage string) error {
	switch {
	case errors.Is(err, hostkey.ErrHostKeyMismatch):
		return fmt.Errorf("%w: %s: %w", protocol.ErrNonRetryable, stage, err)
	case isAuthError(err):
		return fmt.Errorf("%w: %s: %w", protocol.ErrAuthFailed, stage, err)
	default:
		return fmt.Errorf("%s: %w", stage, err)
	}
}

// Connection describes an SSH connection.
type Connection struct {
	log.LoggerInjectable `yaml:"-"`
	Config               `yaml:",inline"`

	sshConfig *sshconfig.Config

	options *Options

	alias string
	name  string

	isWindows *bool
	once      sync.Once
	mu        sync.Mutex

	client               *ssh.Client
	bastion              *Connection
	proxyCmd             *exec.Cmd
	bastionFromProxyJump bool

	done chan struct{}

	keyPaths []string
}

// wireProxyJumpBastion configures the bastion from ProxyJump when no explicit Bastion is set.
// Only the first hop is used; multi-hop ProxyJump chains are not supported.
func (c *Connection) wireProxyJumpBastion(options *Options) error {
	if c.Bastion != nil || len(c.sshConfig.ProxyJump) == 0 {
		return nil
	}

	jump := c.sshConfig.ProxyJump[0]
	if jump == "" || jump == sshConfigNone {
		return nil
	}

	bastionCfg, err := parseProxyJump(jump, c.User)
	if err != nil {
		return fmt.Errorf("ProxyJump: %w", err)
	}
	// Inherit explicit auth from the main connection so the bastion can
	// authenticate with the same pre-loaded keys, key path, and passphrase callback.
	// The bastion connection is established first (before any key is cached), so it
	// needs the same PasswordCallback to decrypt encrypted identity files.
	bastionCfg.AuthMethods = c.AuthMethods
	bastionCfg.KeyPath = c.KeyPath
	bastionCfg.PasswordCallback = c.PasswordCallback
	bastionCfg.IgnoreSSHConfig = c.IgnoreSSHConfig
	options.InjectLoggerTo(bastionCfg, log.KeyProtocol, "ssh-bastion")
	c.Bastion = bastionCfg
	c.bastionFromProxyJump = true
	c.Log().Debug("using ProxyJump as bastion", "jump", jump)
	return nil
}

// applyClientConfig applies the OpenSSH client configuration onto c.sshConfig.
// When IgnoreSSHConfig is set, ~/.ssh/config and the system-wide ssh_config are
// skipped and only OpenSSH's built-in defaults are applied, mirroring
// "ssh -F none".
func (c *Connection) applyClientConfig() error {
	parser := ConfigParser
	if c.IgnoreSSHConfig {
		// Built by need rather than in init() so a failure surfaces as an
		// error here instead of silently dropping the built-in defaults that
		// this option promises to keep.
		defaults, err := defaultsOnlyConfigParser()
		if err != nil {
			return err
		}
		parser = defaults
	}
	if parser == nil {
		return nil
	}
	c.logConfigSource(parser)
	if err := parser.Apply(c.sshConfig, c.Address); err != nil {
		return err //nolint:wrapcheck // Apply already prefixes "failed to apply ssh config"; wrapping repeated the sentence
	}
	return nil
}

// propagatePort carries an explicitly chosen port into the ssh config. Port 22
// is treated as "not explicitly set" so the ssh config files can still supply a
// per-host port, which is what the log line distinguishes -- and there is
// nothing to defer to once those files are skipped.
func (c *Connection) propagatePort() {
	if c.Port != 0 && c.Port != 22 {
		c.sshConfig.Port = c.Port
		c.Log().Debug("propagating explicit port to ssh config", "port", c.Port)
		return
	}
	if c.IgnoreSSHConfig {
		c.Log().Debug("port is default (22) — ssh config files ignored, keeping it", "port", c.Port)
		return
	}
	c.Log().Debug("port is default (22) — deferring to the ssh config files", "port", c.Port)
}

// isDefaultsOnlyParser reports whether parser is the shared defaults-only
// fallback rather than one built from the ssh config files.
func isDefaultsOnlyParser(parser *sshconfig.Parser) bool {
	defaults, err := defaultsOnlyConfigParser()
	return err == nil && parser == defaults
}

// logConfigSource reports which ssh configuration is about to be applied, given
// the parser that will apply it. The files are not always part of it: the
// opt-out skips them, and a parse failure at startup leaves ConfigParser
// holding the defaults-only fallback instead.
//
// That last case warns rather than logging at debug, because settings that the
// user wrote are being ignored and nothing else reports it. It is keyed on the
// parser actually in use and not on errConfigParse alone, so that replacing
// ConfigParser after startup stops the warning along with the fallback it
// described.
func (c *Connection) logConfigSource(parser *sshconfig.Parser) {
	switch {
	case c.IgnoreSSHConfig:
		c.Log().Debug("ignoring ssh config files, applying built-in defaults only")
	case errConfigParse != nil && isDefaultsOnlyParser(parser):
		c.Log().Warn("ssh config files could not be parsed, applying built-in defaults only", "error", errConfigParse)
	default:
		c.Log().Debug("applying ssh config files and built-in defaults")
	}
}

// configureKeepalive applies the ServerAliveInterval from ssh config if no explicit keepalive option was provided.
func (c *Connection) configureKeepalive(options *Options) {
	if options.KeepAliveInterval == nil && c.sshConfig.ServerAliveInterval > 0 {
		d := c.sshConfig.ServerAliveInterval
		options.KeepAliveInterval = &d
		c.Log().Debug("enabling keepalive from ssh config ServerAliveInterval", "interval", d)
	}
}

// NewConnection creates a new SSH connection.
//
// It returns an error when the configuration cannot be resolved: an unrecognized
// or invalid key in SSHConfigOptions, an ssh config that fails to apply, or a
// ProxyJump that cannot be parsed. Nothing is dialed here, so a connection it
// returns has not yet contacted the host.
func NewConnection(cfg Config, opts ...Option) (*Connection, error) {
	options := NewOptions(opts...)
	options.InjectLoggerTo(&cfg, log.KeyProtocol, "ssh-config")
	if options.IgnoreSSHConfig {
		cfg.IgnoreSSHConfig = true
	}
	// SetDefaults cascades IgnoreSSHConfig to an explicitly configured bastion.
	cfg.SetDefaults()

	c := &Connection{Config: cfg, options: options} //nolint:varnamelen
	options.InjectLoggerTo(c, log.KeyProtocol, "ssh")
	c.sshConfig = &sshconfig.Config{
		User: c.User,
		Host: c.Address,
	}
	c.Log().Debug("building ssh config", "user", c.User, "host", c.Address)

	c.propagatePort()

	if c.KeyPath != nil {
		c.sshConfig.IdentityFile = []string{*c.KeyPath}
		c.Log().Debug("propagating key path to ssh config", "key_path", *c.KeyPath)
	}

	if len(c.SSHConfigOptions) > 0 {
		c.Log().Debug("applying options to ssh config", "count", len(c.SSHConfigOptions))
		setter, err := sshconfig.NewSetter(c.sshConfig)
		if err != nil {
			return nil, fmt.Errorf("create sshconfig setter: %w", err)
		}
		setter.ErrorOnUnknownFields = true
		if err := c.SSHConfigOptions.ApplyTo(setter); err != nil {
			return nil, fmt.Errorf("%w: %w", protocol.ErrValidationFailed, err)
		}
	}

	if err := c.applyClientConfig(); err != nil {
		return nil, err
	}

	if c.sshConfig.Port != 0 {
		c.Port = c.sshConfig.Port
	}
	c.Log().Debug("resolved final port", "port", c.Port)

	if err := c.wireProxyJumpBastion(options); err != nil {
		return nil, err
	}

	// If no explicit keepalive option was provided, honor ServerAliveInterval from the ssh config.
	// Note: platform-embedded defaults are included (e.g. macOS defaults to 30s), so a rig binary
	// built on macOS will enable keepalive for all connections unless explicitly overridden.
	// Pass WithKeepAlive(0) to disable keepalive regardless of the ssh config value.
	c.configureKeepalive(options)

	return c, nil
}

// errSkipCache is a sentinel used by pkeySigner when the failure is conditional
// on per-connection state (BatchMode, PasswordCallback). clientConfig uses it to
// skip caching so the same key path can be retried by a connection with different
// settings in the same process.
var errSkipCache = errors.New("skip signer cache")

// skipCacheError wraps an error and marks it as non-cacheable via errSkipCache.
// Its Error() returns only the inner message so the sentinel text never appears
// in user-facing output while errors.Is(err, errSkipCache) still works.
type skipCacheError struct{ inner error }

func (e *skipCacheError) Error() string   { return e.inner.Error() }
func (e *skipCacheError) Unwrap() []error { return []error{errSkipCache, e.inner} }

func skipCache(err error) error { return &skipCacheError{inner: err} }

var (
	signerCache = sync.Map{}

	knownHostsMU sync.Mutex
	globalOnce   sync.Once

	// ErrChecksumMismatch is returned when the checksum of an uploaded file does not match expectation.
	ErrChecksumMismatch = errors.New("checksum mismatch")
)

// configParserOrDefaults picks what [ConfigParser] is initialized to from the
// outcome of parsing the ssh config files.
//
// A syntax error anywhere in ~/.ssh/config or the system-wide ssh_config fails
// the whole parse, and leaving ConfigParser nil for that would cost every
// connection OpenSSH's built-in defaults as well -- no IdentityFile, no
// UserKnownHostsFile, no StrictHostKeyChecking -- silently, because nothing
// reports it. Falling back to the defaults-only parser keeps those, losing only
// the file-derived settings that could not be read anyway.
//
// Assigning nil to ConfigParser by hand still means "apply nothing at all", and
// remains the way to opt out of the defaults too.
func configParserOrDefaults(parser *sshconfig.Parser, err error) *sshconfig.Parser {
	if err == nil {
		return parser
	}
	defaults, defaultsErr := defaultsOnlyConfigParser()
	if defaultsErr != nil {
		return nil
	}
	return defaults
}

// TODO make the parser initialization more elegant.
func init() {
	globalOnce.Do(func() {
		parser, err := sshconfig.NewParser(nil)
		errConfigParse = err
		ConfigParser = configParserOrDefaults(parser, err)
	})
}

// Dial initiates a connection to the addr from the remote host.
func (c *Connection) Dial(network, address string) (net.Conn, error) {
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return nil, errNotConnected
	}
	conn, err := client.Dial(network, address)
	if err != nil {
		return nil, fmt.Errorf("ssh dial: %w", err)
	}
	return conn, nil
}

func (c *Connection) keypathsFromConfig(ctx context.Context) []string {
	log.Trace(ctx, "trying to get a keyfile path from ssh config", log.KeyHost, c)
	idf := slices.Compact(c.sshConfig.IdentityFile)

	if len(idf) > 0 {
		log.Trace(ctx, fmt.Sprintf("detected %d identity file paths from ssh config", len(idf)), log.KeyFile, idf)
		return idf
	}
	log.Trace(ctx, "no identity file paths found in ssh config")
	return []string{}
}

// SetDefaults sets various default values.
func (c *Connection) SetDefaults(ctx context.Context) {
	c.once.Do(func() {
		if c.sshConfig.Port != 0 {
			c.Port = c.sshConfig.Port
		}

		if c.sshConfig.Hostname != "" {
			c.alias = c.Address
			c.Address = c.sshConfig.Hostname
		}

		for _, p := range c.keypathsFromConfig(ctx) {
			expanded, err := homedir.ExpandFile(p)
			if err != nil {
				log.Trace(ctx, "expand and validate", log.KeyFile, p, log.KeyError, err)
				continue
			}
			c.Log().Debug("using identity file", log.KeyFile, expanded)
			c.keyPaths = append(c.keyPaths, expanded)
		}
	})
}

// Protocol returns the protocol family, "SSH".
func (c *Connection) Protocol() string {
	return "SSH"
}

// ProtocolName returns the implementation name, "SSH".
func (c *Connection) ProtocolName() string {
	return "SSH"
}

// IPAddress returns the connection address.
func (c *Connection) IPAddress() string {
	return c.Address
}

// keepaliveTimeout bounds how long IsConnected waits for the server to answer
// its keepalive. A var, not a const, so tests can lower it.
var keepaliveTimeout = 10 * time.Second

// IsConnected returns true if the connection is open.
//
// It asks the server for a reply. A server that does not answer within
// keepaliveTimeout is taken to be gone: the connection is closed, which also
// releases anything else waiting on it, and IsConnected returns false.
func (c *Connection) IsConnected() bool {
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil || client.Conn == nil {
		return false
	}

	// SendRequest waits for the reply with no way to cancel it, and a
	// connection that has gone silent never sends one.
	reply := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@rig", true, nil)
		reply <- err
	}()

	timer := time.NewTimer(keepaliveTimeout)
	defer timer.Stop()
	select {
	case err := <-reply:
		return err == nil
	case <-timer.C:
		c.Log().Debug("ssh keepalive went unanswered, closing the connection", log.HostAttr(c))
		c.mu.Lock()
		if c.client == client {
			c.disconnect()
		}
		c.mu.Unlock()
		return false
	}
}

// ConfigParser is an instance of rig/v2/sshconfig.Parser - it is exported here for weird design decisions made in rig v0.x and will be removed in rig v2 final.
//
// Setting it to nil disables the ssh config layer completely, including
// OpenSSH's built-in defaults. To drop only the config files while keeping
// those defaults, use Config.IgnoreSSHConfig or [WithoutSSHConfig] instead.
var ConfigParser *sshconfig.Parser

// errConfigParse records why the ssh config files could not be read, in which
// case [ConfigParser] holds the defaults-only fallback instead of them. It is a
// recorded cause rather than a sentinel; nothing matches on it with errors.Is.
var errConfigParse error

// defaultsOnlyConfigParser returns the parser used in place of [ConfigParser]
// when Config.IgnoreSSHConfig is set. Passing a reader makes the parser use it
// instead of the config files, so an empty one means ~/.ssh/config and the
// system-wide ssh_config are never read while OpenSSH's built-in defaults
// (IdentityFile, UserKnownHostsFile, StrictHostKeyChecking, Port, ...) are
// still applied. This mirrors "ssh -F none". Sharing one parser is safe because
// Apply takes the parser's mutex and rewinds its iterator on entry, not because
// the parser is free of state.
var defaultsOnlyConfigParser = sync.OnceValues(func() (*sshconfig.Parser, error) {
	parser, err := sshconfig.NewParser(strings.NewReader(""))
	if err != nil {
		return nil, fmt.Errorf("create defaults-only ssh config parser: %w", err)
	}
	return parser, nil
})

// String returns the connection's printable name.
func (c *Connection) String() string {
	if c.name == "" {
		c.name = net.JoinHostPort(c.Address, strconv.Itoa(c.Port))
	}

	return c.name
}

// disconnect performs the actual disconnect. Caller must hold c.mu or ensure
// single-threaded access (e.g. during initial connect/disconnect lifecycle).
func (c *Connection) disconnect() {
	if c.client == nil {
		return
	}
	if c.options.KeepAliveInterval != nil && c.done != nil {
		close(c.done)
		c.done = nil
	}
	// The transport goes first. Closing the client sends a close over the
	// proxy command or the bastion's forwarded channel, which blocks if that
	// link has stalled; with the link already torn down it returns at once.
	// A bastion's own Disconnect does the same, so nested bastions are torn
	// down from the bottom up.
	if c.proxyCmd != nil {
		if c.proxyCmd.Process != nil {
			buildKillFunc(c.proxyCmd)()
		}
		c.proxyCmd = nil
	}
	if c.bastion != nil {
		c.bastion.Disconnect()
		c.bastion = nil
	}
	c.client.Close()
	c.client = nil
}

// Disconnect closes the SSH connection.
func (c *Connection) Disconnect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disconnect()
}

// detectWindows probes the remote host to determine whether it is running
// Windows and stores the result in the cache. The caller is responsible for
// ensuring the connection is established before calling this method.
// If called concurrently, the probe may run more than once, but the cached
// result is always consistent.
func (c *Connection) detectWindows(ctx context.Context) bool {
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()

	if client == nil {
		return false
	}

	serverVersion := strings.ToLower(string(client.ServerVersion()))
	log.Trace(ctx, "checking if host is windows", "server_version", serverVersion)

	boolPtr := func(b bool) *bool { return &b }
	var isWin bool
	switch {
	case strings.Contains(serverVersion, "windows"):
		isWin = true
	case isKnownPosix(serverVersion):
		isWin = false
	default:
		isWinProc, err := c.StartProcess(ctx, "ver.exe", nil, nil, nil)
		isWin = err == nil && isWinProc.Wait() == nil
		// Don't cache a probe that failed due to context cancellation — the
		// result would be a false negative that persists for the lifetime of
		// the connection.
		if ctx.Err() != nil {
			return false
		}
	}

	log.Trace(ctx, fmt.Sprintf("host is windows: %t", isWin))

	c.mu.Lock()
	c.isWindows = boolPtr(isWin)
	c.mu.Unlock()

	return isWin
}

// IsWindows is true when the host is running windows.
// The result is cached after the first probe; subsequent calls are O(1).
// For reliable context propagation, Connect should be called first —
// detection is also triggered during Connect using the connect context.
func (c *Connection) IsWindows() bool {
	c.mu.Lock()
	if c.isWindows != nil {
		result := *c.isWindows
		c.mu.Unlock()
		return result
	}
	c.mu.Unlock()

	// Fallback: probe with a bounded background context.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.detectWindows(ctx)
}

// hostKeyPolicy is how a known_hosts file is applied, which is what
// StrictHostKeyChecking selects.
type hostKeyPolicy int

const (
	// hostKeyAcceptNew records the key of a host that is not in known_hosts yet
	// and accepts it, while a host whose recorded key has changed is refused.
	// OpenSSH's "accept-new".
	hostKeyAcceptNew hostKeyPolicy = iota

	// hostKeyStrict refuses any host that is not already in known_hosts and
	// never records a key. OpenSSH's "yes".
	hostKeyStrict

	// hostKeyPermissive accepts an unknown host and a changed key alike.
	// OpenSSH's "no" and "off".
	hostKeyPermissive
)

// permissive reports whether mismatches are tolerated, which is the one knob
// the hostkey callbacks take.
func (p hostKeyPolicy) permissive() bool {
	return p == hostKeyPermissive
}

// devNull is the conventional discard-everything path. Pointing a known_hosts
// option at it is taken as shorthand for not verifying host keys, except under
// strict checking -- see [hostKeyRejectAll].
const devNull = "/dev/null"

// hostKeyRejectAll refuses every host key.
//
// It stands in for a known_hosts of /dev/null under strict checking. For the
// recording policies that path works out to accepting everything anyway, since
// the file reads back empty and so every host is new, and the hostkey package
// takes the shortcut of not verifying at all. Strict must not degrade the same
// way: /dev/null is not permission to skip verification, it is a trust source
// with nothing in it, and nothing verifies against nothing. OpenSSH arrives at
// the same place, an empty known_hosts file plus StrictHostKeyChecking=yes
// leaving every host unknown and every connection refused.
func hostKeyRejectAll(source string) ssh.HostKeyCallback {
	return func(hostname string, _ net.Addr, _ ssh.PublicKey) error {
		return fmt.Errorf("%w: unknown host %s: no trusted host keys (%s)",
			hostkey.ErrHostKeyMismatch, hostname, source)
	}
}

// knownhostsCallback builds a validator that records the key of a host it has
// not seen, so it serves accept-new and the permissive policy; strict is built
// by [strictHostkeyCallback] instead, which must not write anything.
//
// writePath is where a new key is appended, and alsoVerify carries the rest of
// the trust set. Both are needed: a host is only new when no file knows it, so
// verifying against the append target alone would record and accept a key that
// another user file or a system-wide one already contradicts.
func knownhostsCallback(writePath string, alsoVerify []string, policy hostKeyPolicy, hash, checkIP bool) (ssh.HostKeyCallback, error) {
	var err error
	var callback ssh.HostKeyCallback
	if checkIP {
		callback, err = hostkey.KnownHostsFilesCallbackWithIPCheck(writePath, alsoVerify, policy.permissive(), hash)
	} else {
		callback, err = hostkey.KnownHostsFilesCallback(writePath, alsoVerify, policy.permissive(), hash)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: create host key validator: %w", protocol.ErrNonRetryable, err)
	}
	return callback, nil
}

// knownhostsGlobalCallback builds a validator for a global known_hosts file.
// These are never written to whatever the policy is -- they are system files
// such as /etc/ssh/ssh_known_hosts.
//
// This is reached only when there is no user file to record keys in, which
// UserKnownHostsFile none asks for. accept-new still has to accept a host it
// has not seen there, so it is wrapped: read-only alone would refuse one, which
// is the strict behaviour, and reducing the policy to mismatch tolerance would
// leave accept-new indistinguishable from yes on this path.
func knownhostsGlobalCallback(paths []string, policy hostKeyPolicy, checkIP bool) (ssh.HostKeyCallback, error) {
	var err error
	var callback ssh.HostKeyCallback
	if checkIP {
		callback, err = hostkey.KnownHostsReadOnlyFilesCallbackWithIPCheck(paths, policy.permissive())
	} else {
		callback, err = hostkey.KnownHostsReadOnlyFilesCallback(paths, policy.permissive())
	}
	if err != nil {
		return nil, fmt.Errorf("create host key validator for %s: %w", strings.Join(paths, ", "), err)
	}
	if policy == hostKeyAcceptNew {
		// Wrapping one aggregate checker rather than each file in turn is what
		// makes this safe: "not on file" has to mean absent from every global
		// file, or a conflicting key in a later one would never be reached.
		callback = hostkey.AcceptUnknownHosts(callback)
	}
	return callback, nil
}

// hostKeyPolicyFor reads the policy out of StrictHostKeyChecking.
//
// "ask" cannot be honoured as OpenSSH does it, since rig has no terminal to ask
// at, and failing every first connection instead would be a poor trade for a
// library that provisions hosts. It is treated as "accept-new", which is also
// what an unset value has always done here: record a new host, refuse a changed
// key. Callers that want a first connection refused can say so with "yes".
func hostKeyPolicyFor(ctx context.Context, conn *Connection) hostKeyPolicy {
	shkc := conn.sshConfig.StrictHostKeyChecking
	switch {
	case shkc.IsFalse():
		log.Trace(ctx, "config StrictHostKeyChecking is 'no', host key mismatches are tolerated", log.KeyHost, conn)
		return hostKeyPermissive
	case shkc.IsTrue():
		log.Trace(ctx, "config StrictHostKeyChecking is 'yes', unknown hosts are refused", log.KeyHost, conn)
		return hostKeyStrict
	case shkc.IsAcceptNew():
		log.Trace(ctx, "config StrictHostKeyChecking is 'accept-new'", log.KeyHost, conn)
		return hostKeyAcceptNew
	default:
		if shkc.IsAsk() {
			log.Trace(ctx, "config StrictHostKeyChecking is 'ask', treating it as 'accept-new'", log.KeyHost, conn)
		}
		return hostKeyAcceptNew
	}
}

func shouldHash(ctx context.Context, c *Connection) bool {
	if c.sshConfig.HashKnownHosts.IsTrue() {
		log.Trace(ctx, "config HashKnownHosts is set", log.KeyHost, c)
		return true
	}
	return false
}

func (c *Connection) hostkeyCallback(ctx context.Context, checkIP bool) (ssh.HostKeyCallback, error) {
	knownHostsMU.Lock()
	defer knownHostsMU.Unlock()

	policy := hostKeyPolicyFor(ctx, c)
	hash := shouldHash(ctx, c)

	if checkIP {
		log.Trace(ctx, "CheckHostIP enabled, IP verification active", log.KeyHost, c)
	}

	khPaths, fromEnv, insecure := c.userKnownHostsPaths(ctx)
	if insecure {
		// An empty SSH_KNOWN_HOSTS is rig's own switch for skipping host key
		// verification. It cannot outrank an explicit request for strict
		// checking: refusing is the only answer that honours both, and a caller
		// who wants the switch can stop asking for "yes".
		if policy == hostKeyStrict {
			return hostKeyRejectAll("SSH_KNOWN_HOSTS is empty"), nil
		}
		return hostkey.InsecureIgnoreHostKeyCallback, nil
	}

	// The global files join the trust set only when the user path came from the
	// config: SSH_KNOWN_HOSTS overrides the configured paths rather than adding
	// to them, and joining the globals to it would quietly widen what an
	// explicit override is meant to narrow.
	globalPaths := c.sshConfig.GlobalKnownHostsFile
	if fromEnv {
		globalPaths = nil
	}

	// Strict reads every trust source together and writes to none of them, so
	// it does not care which file the user's own entries would go in.
	if policy == hostKeyStrict {
		return strictHostkeyCallback(ctx, khPaths, globalPaths, checkIP)
	}

	// A recording policy needs one file to write to, and OpenSSH appends to the
	// first of the list -- but it still decides "is this host new?" against
	// every file, so the rest of the set comes along for verification only.
	if len(khPaths) > 0 {
		log.Trace(ctx, "recording new host keys in known_hosts file", log.KeyHost, c, log.KeyFile, khPaths[0])
		alsoVerify, _, _ := usableKnownHostsPaths(ctx, append(slices.Clone(khPaths[1:]), globalPaths...))
		return knownhostsCallback(khPaths[0], alsoVerify, policy, hash, checkIP)
	}

	return globalKnownHostsCallback(ctx, globalPaths, policy, checkIP)
}

// userKnownHostsPaths resolves the user known_hosts files: SSH_KNOWN_HOSTS when
// that is set, otherwise every UserKnownHostsFile entry that expands. The slice
// is empty when there is none to use.
//
// The order is the config's, which matters because the two readings of this
// option differ: a policy that records a key writes to the first entry, the way
// OpenSSH does, while a policy that only verifies reads all of them as one trust
// set. The default list has two entries (~/.ssh/known_hosts and
// ~/.ssh/known_hosts2), so ignoring the rest would refuse a host pinned in the
// second file.
//
// fromEnv says the paths came from the environment, which replaces the
// configured files rather than joining them -- the documented meaning of
// SSH_KNOWN_HOSTS is that it overrides the config, so a caller pointing rig at
// one file gets that file and nothing else. insecure reports the other half of
// that switch: an empty value asks for host key verification to be skipped
// altogether.
func (c *Connection) userKnownHostsPaths(ctx context.Context) (paths []string, fromEnv, insecure bool) {
	if envPath, ok := hostkey.KnownHostsPathFromEnv(); ok {
		if envPath == "" {
			return nil, true, true
		}
		c.Log().Debug("using known_hosts file from SSH_KNOWN_HOSTS", log.HostAttr(c), log.KeyFile, envPath)
		return []string{envPath}, true, false
	}

	// "none" anywhere in the list disables user known_hosts entirely; check
	// the full list before committing to any path.
	if slices.Contains(c.sshConfig.UserKnownHostsFile, sshConfigNone) {
		return nil, false, false
	}
	// Deliberately nil rather than an empty slice, so "nothing configured" and
	// "none" resolve alike.
	var expanded []string
	for _, f := range c.sshConfig.UserKnownHostsFile {
		log.Trace(ctx, "trying known_hosts file from ssh config", log.KeyHost, c, log.KeyFile, f)
		if exp, err := homedir.Expand(f); err == nil {
			expanded = append(expanded, exp)
		}
	}
	return expanded, false, false
}

// usableKnownHostsPaths expands paths and keeps the ones that can hold entries:
// regular files this process can open, in the order given. Anything else
// contributes nothing rather than failing the connection -- a path that will not
// expand, one that is absent, a directory, one the process may not read.
//
// sawDevNull reports whether the null device was among them, which callers that
// read it as "verify nothing" need to know; it is never returned as usable,
// since it can hold no entries. lastErr carries the most recent reason a path
// was dropped, for callers that have to explain why nothing was left.
func usableKnownHostsPaths(ctx context.Context, paths []string) (usable []string, sawDevNull bool, lastErr error) {
	for _, path := range paths {
		exp, err := homedir.Expand(path)
		if err != nil {
			lastErr = err
			log.Trace(ctx, "skipping known_hosts file (expand failed)", log.KeyFile, path, log.KeyError, err)
			continue
		}
		if exp == devNull {
			sawDevNull = true
			continue
		}
		// Opened rather than stat'd, because reading it is what the trust set
		// will do: a file whose mode denies this process passes every stat and
		// then fails the parse, which takes the whole callback -- and the
		// connection -- down with it instead of contributing nothing.
		file, err := os.Open(exp)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				lastErr = err
			}
			log.Trace(ctx, "skipping known_hosts file", log.KeyFile, exp, log.KeyError, err)
			continue
		}
		stat, err := file.Stat()
		if closeErr := file.Close(); closeErr != nil {
			log.Trace(ctx, "failed to close known_hosts file", log.KeyFile, exp, log.KeyError, closeErr)
		}
		if err != nil {
			lastErr = err
			log.Trace(ctx, "skipping known_hosts file", log.KeyFile, exp, log.KeyError, err)
			continue
		}
		if !stat.Mode().IsRegular() {
			lastErr = fmt.Errorf("%w: %s", errNotRegularFile, exp)
			log.Trace(ctx, "skipping non-regular known_hosts file", log.KeyFile, exp)
			continue
		}
		usable = append(usable, exp)
	}
	return usable, sawDevNull, lastErr
}

// strictHostkeyCallback builds the validator for StrictHostKeyChecking=yes.
//
// Every user file and every global one is read as a single trust set rather than
// the first usable one winning, because that is how OpenSSH reads them: a key an
// administrator put in /etc/ssh/ssh_known_hosts counts even when the user's own
// file has never heard of the host, and so does one in the second entry of a
// UserKnownHostsFile list. Under the recording policies the
// distinction is invisible -- an unknown host is simply added to the user file
// and the connection proceeds -- so it only becomes visible once a policy
// starts refusing.
//
// Nothing is written, which is the whole of what strict means. A file that is
// missing, or is not a file at all, contributes nothing rather than failing the
// connection outright, and when that leaves no trust source at all every host
// is unknown: /dev/null included, which is not permission to skip verification
// under this policy.
func strictHostkeyCallback(ctx context.Context, userPaths, globalPaths []string, checkIP bool) (ssh.HostKeyCallback, error) {
	paths := make([]string, 0, len(userPaths)+len(globalPaths))
	paths = append(paths, userPaths...)
	paths = append(paths, globalPaths...)

	usable, _, _ := usableKnownHostsPaths(ctx, paths)

	if len(usable) == 0 {
		log.Trace(ctx, "no usable known_hosts file, strict checking refuses every host")
		return hostKeyRejectAll("no known_hosts file to verify against"), nil
	}

	log.Trace(ctx, "using known_hosts files for strict checking", log.KeyFile, strings.Join(usable, ", "))

	var err error
	var callback ssh.HostKeyCallback
	if checkIP {
		callback, err = hostkey.KnownHostsReadOnlyFilesCallbackWithIPCheck(usable, false)
	} else {
		callback, err = hostkey.KnownHostsReadOnlyFilesCallback(usable, false)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: create host key validator: %w", protocol.ErrNonRetryable, err)
	}
	return callback, nil
}

// globalKnownHostsCallback builds a validator from the global known_hosts files.
//
// Every usable file goes into one checker rather than the first one winning,
// the way OpenSSH reads them: a host absent from the first file may be on file
// in the second, and under accept-new that difference decides whether an
// unknown host is accepted or a conflicting key is caught.
func globalKnownHostsCallback(ctx context.Context, paths []string, policy hostKeyPolicy, checkIP bool) (ssh.HostKeyCallback, error) {
	usable, sawDevNull, lastErr := usableKnownHostsPaths(ctx, paths)

	if len(usable) > 0 {
		log.Trace(ctx, "using global known_hosts files", log.KeyFile, strings.Join(usable, ", "))
		cb, err := knownhostsGlobalCallback(usable, policy, checkIP)
		if err == nil {
			return cb, nil
		}
		lastErr = err
		log.Trace(ctx, "global known_hosts files unusable", log.KeyError, err)
	}

	// The null device holds no entries, so it only decides anything once there
	// is nothing else: listed alongside a real file it is simply an empty
	// source, and short-circuiting on it would skip the file that does have
	// something to say. Alone it means the system asks for no verification.
	if len(usable) == 0 && sawDevNull {
		log.Trace(ctx, "global known_hosts is only the null device, not verifying host keys")
		return hostkey.InsecureIgnoreHostKeyCallback, nil
	}

	if lastErr != nil {
		return nil, fmt.Errorf("%w: global known_hosts: %w", protocol.ErrNonRetryable, lastErr)
	}
	return nil, fmt.Errorf("%w: no known_hosts file found", protocol.ErrNonRetryable)
}

// mergeSigners combines key-file signers and agent signers, deduplicating by
// public key bytes. Key-file signers take priority (appear first).
func mergeSigners(keySigners, agentSigners []ssh.Signer) []ssh.Signer {
	seen := make(map[string]struct{}, len(keySigners))
	out := make([]ssh.Signer, 0, len(keySigners)+len(agentSigners))
	for _, s := range keySigners {
		k := string(s.PublicKey().Marshal())
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range agentSigners {
		k := string(s.PublicKey().Marshal())
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

// loadAgentSigners returns the signers offered by the ssh agent, honoring the
// IdentityAgent ssh config option, and a closer for the agent connection. The
// caller must invoke the closer after the SSH handshake completes because the
// signers rely on it for signing. An IdentityAgent value of "none" disables the
// agent. A non-empty value selects a custom agent socket. An empty value falls
// back to the default agent (SSH_AUTH_SOCK). Agent connection and signer-listing
// failures are non-fatal: they are logged at trace level and the function returns
// nil signers with a no-op closer. A successful agent connection is logged at
// debug level.
func (c *Connection) loadAgentSigners(ctx context.Context) ([]ssh.Signer, func()) {
	if string(c.sshConfig.IdentityAgent) == sshConfigNone {
		log.Trace(ctx, "IdentityAgent is 'none', skipping ssh agent")
		return nil, func() {}
	}
	sock := c.sshConfig.IdentityAgent.Socket()

	var agentClient cryptoagent.Agent
	var closer io.Closer
	var err error
	if sock != "" {
		agentClient, closer, err = agent.NewClientFromSocket(sock)
	} else {
		agentClient, closer, err = agent.NewClient()
	}
	if err != nil {
		log.Trace(ctx, "failed to get ssh agent client", log.ErrorAttr(err))
		return nil, func() {}
	}
	closeAgent := func() {}
	if closer != nil {
		closeAgent = func() { _ = closer.Close() }
	}
	c.Log().Debug("using ssh agent")
	signers, err := agentClient.Signers()
	if err != nil {
		log.Trace(ctx, "failed to list signers from ssh agent", log.ErrorAttr(err))
		closeAgent()
		return nil, func() {}
	}
	return signers, closeAgent
}

// certSignerFromFile loads a user certificate from certPath and combines it
// with signer. Returns nil if the file is missing, not a user certificate, or
// its key does not match signer.
func (c *Connection) certSignerFromFile(ctx context.Context, certPath string, signer ssh.Signer) ssh.Signer {
	expanded, err := homedir.Expand(certPath)
	if err != nil {
		log.Trace(ctx, "expand certificate file path failed", log.FileAttr(certPath), log.ErrorAttr(err))
		return nil
	}
	certPath = expanded
	data, err := os.ReadFile(certPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Trace(ctx, "read certificate file failed", log.FileAttr(certPath), log.ErrorAttr(err))
		}
		return nil
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(data)
	if err != nil {
		log.Trace(ctx, "parse certificate file failed", log.FileAttr(certPath), log.ErrorAttr(err))
		return nil
	}
	cert, ok := pub.(*ssh.Certificate)
	if !ok {
		log.Trace(ctx, "not a certificate", log.FileAttr(certPath))
		return nil
	}
	if cert.CertType != ssh.UserCert {
		log.Trace(ctx, "skipping non-user certificate", log.FileAttr(certPath))
		return nil
	}
	if !bytes.Equal(cert.Key.Marshal(), signer.PublicKey().Marshal()) {
		log.Trace(ctx, "certificate key does not match identity", log.FileAttr(certPath))
		return nil
	}
	cs, err := ssh.NewCertSigner(cert, signer)
	if err != nil {
		log.Trace(ctx, "create cert signer failed", log.FileAttr(certPath), log.ErrorAttr(err))
		return nil
	}
	c.Log().Debug("using certificate for authentication", log.KeyFile, certPath)
	return cs
}

// certSignerForSigner tries to find a certificate for signer. Explicit
// CertificateFile entries are tried first (skipping "none"), then the implicit
// keyPath+"-cert.pub" as fallback. When "none" appears in CertificateFile the
// implicit fallback is suppressed; note that sshconfig.Setter.Finalize()
// normalizes a lone ["none"] to nil, so this guard only takes effect for
// programmatically-constructed configs that skip Finalize. keyPath must already
// be expanded (caller's responsibility). Each candidate is expanded with
// homedir.Expand so that CertificateFile entries set programmatically also work.
// Returns nil when no matching certificate is found.
func (c *Connection) certSignerForSigner(ctx context.Context, signer ssh.Signer, keyPath string) ssh.Signer {
	hasNone := slices.Contains(c.sshConfig.CertificateFile, sshConfigNone)
	candidates := make([]string, 0, len(c.sshConfig.CertificateFile)+1)
	for _, p := range c.sshConfig.CertificateFile {
		if p != sshConfigNone {
			candidates = append(candidates, p)
		}
	}
	if !hasNone {
		candidates = append(candidates, keyPath+"-cert.pub")
	}
	for _, certPath := range candidates {
		if cs := c.certSignerFromFile(ctx, certPath, signer); cs != nil {
			return cs
		}
	}
	return nil
}

// loadKeySigners loads signers for each configured key path, using signerCache
// to avoid re-parsing keys. Agent-backed signers (for .pub files or encrypted
// keys) are not cached because they require a live agent connection. When a
// certificate is found for a key (implicit <path>-cert.pub or CertificateFile),
// the cert signer is offered first and the plain signer is offered as fallback.
func (c *Connection) loadKeySigners(ctx context.Context, agentSigners []ssh.Signer) []ssh.Signer {
	var keySigners []ssh.Signer
	for _, keyPath := range c.keyPaths {
		keyPath, err := homedir.Expand(keyPath)
		if err != nil {
			log.Trace(ctx, "expand keypath", log.FileAttr(keyPath), log.ErrorAttr(err))
			continue
		}
		if cached, ok := signerCache.Load(keyPath); ok {
			switch v := cached.(type) {
			case ssh.Signer:
				log.Trace(ctx, "using cached signer", log.FileAttr(keyPath))
				if cs := c.certSignerForSigner(ctx, v, keyPath); cs != nil {
					keySigners = append(keySigners, cs)
				}
				keySigners = append(keySigners, v)
			case error:
				log.Trace(ctx, "already discarded key", log.FileAttr(keyPath), log.ErrorAttr(v))
			default:
				log.Trace(ctx, fmt.Sprintf("unexpected type %T for cached signer for %s", cached, keyPath))
			}
			continue
		}
		signer, fromAgent, err := c.pkeySigner(ctx, agentSigners, keyPath)
		if err != nil {
			c.Log().Debug("failed to obtain a signer for identity", log.KeyFile, keyPath, log.ErrorAttr(err))
			if !errors.Is(err, errSkipCache) {
				signerCache.Store(keyPath, err)
			}
		} else {
			if !fromAgent {
				signerCache.Store(keyPath, signer)
			}
			if cs := c.certSignerForSigner(ctx, signer, keyPath); cs != nil {
				keySigners = append(keySigners, cs)
			}
			keySigners = append(keySigners, signer)
		}
	}
	return keySigners
}

func applySSHConfigOptions(sshCfg *sshconfig.Config, config *ssh.ClientConfig) {
	if len(sshCfg.Ciphers) > 0 {
		config.Ciphers = sshCfg.Ciphers
	}
	if len(sshCfg.KexAlgorithms) > 0 {
		config.KeyExchanges = sshCfg.KexAlgorithms
	}
	if len(sshCfg.MACs) > 0 {
		config.MACs = sshCfg.MACs
	}
	if len(sshCfg.HostKeyAlgorithms) > 0 {
		config.HostKeyAlgorithms = sshCfg.HostKeyAlgorithms
	}
	if sshCfg.RekeyLimit.MaxData > 0 {
		config.RekeyThreshold = uint64(sshCfg.RekeyLimit.MaxData)
	}
}

// preferKnownHostKeys orders the host key algorithms so that a key
// [Connection.hostkeyCallback] has on file for the host is asked for first.
func (c *Connection) preferKnownHostKeys(ctx context.Context, algorithms []string) []string {
	paths, fromEnv, _ := c.userKnownHostsPaths(ctx)
	if !fromEnv {
		paths = append(paths, c.sshConfig.GlobalKnownHostsFile...)
	}
	paths, _, _ = usableKnownHostsPaths(ctx, paths)

	name := c.Address
	if alias := c.sshConfig.HostKeyAlias; alias != "" {
		name = strings.Trim(alias, "[]")
	}
	return hostkey.PreferKnownAlgorithms(paths, net.JoinHostPort(name, strconv.Itoa(c.Port)), algorithms)
}

func (c *Connection) clientConfig(ctx context.Context) (*ssh.ClientConfig, func(), error) {
	config := &ssh.ClientConfig{
		User: c.User,
	}

	// CheckHostIP is skipped when HostKeyAlias is set: the alias may not resolve
	// to the actual TCP address, so IP verification against known_hosts would
	// give wrong results. This matches OpenSSH behaviour.
	checkIP := c.sshConfig.CheckHostIP.IsTrue() && c.sshConfig.HostKeyAlias == ""
	hkc, err := c.hostkeyCallback(ctx, checkIP)
	if err != nil {
		return nil, func() {}, err
	}
	if c.sshConfig.HostKeyAlias != "" {
		log.Trace(ctx, "using HostKeyAlias for known_hosts lookup", log.KeyHost, c, "alias", c.sshConfig.HostKeyAlias)
		hkc = hostkey.WithAlias(hkc, c.sshConfig.HostKeyAlias)
	}
	config.HostKeyCallback = hkc

	applySSHConfigOptions(c.sshConfig, config)
	config.HostKeyAlgorithms = c.preferKnownHostKeys(ctx, config.HostKeyAlgorithms)

	// PubkeyAuthentication is honored from the ssh config. When set to "no", all
	// public key authentication (ssh agent and identity files) is skipped.
	// PasswordAuthentication from ssh_config is not honored: rig does not read
	// passwords from config. Callers can still enable password auth by supplying
	// ssh.Password(...) via AuthMethods.
	pubkeyEnabled := !c.sshConfig.PubkeyAuthentication.IsFalse()

	var agentSigners []ssh.Signer
	agentClose := func() {}
	if pubkeyEnabled {
		agentSigners, agentClose = c.loadAgentSigners(ctx)
	} else {
		log.Trace(ctx, "public key authentication disabled by ssh config (PubkeyAuthentication no)")
	}

	if len(c.AuthMethods) > 0 {
		log.Trace(ctx, "using passed-in auth methods", "count", len(c.AuthMethods))
		config.Auth = c.AuthMethods
		return config, agentClose, nil
	}

	var keySigners []ssh.Signer
	if pubkeyEnabled {
		keySigners = c.loadKeySigners(ctx, agentSigners)
	}

	agentForAuth := agentSigners
	if c.sshConfig.IdentitiesOnly.IsTrue() {
		agentForAuth = nil
	}
	combined := mergeSigners(keySigners, agentForAuth)
	if len(combined) > 0 {
		c.Log().Debug("using public key authentication", "num_keys", len(combined))
		config.Auth = append(config.Auth, ssh.PublicKeys(combined...))
	}

	if len(config.Auth) == 0 {
		return nil, agentClose, fmt.Errorf("%w: no usable authentication method found", protocol.ErrNonRetryable)
	}

	return config, agentClose, nil
}

// dialWithDeadline opens a TCP channel through this connection to dst, honouring
// ctx cancellation and the given deadline. The goroutine running Dial is
// unblocked by disconnecting this connection when the deadline or ctx fires.
func (c *Connection) dialWithDeadline(ctx context.Context, deadline time.Time, dst string) (net.Conn, error) {
	dialCtx := ctx
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	type result struct {
		conn net.Conn
		err  error
	}
	dialResult := make(chan result, 1)
	go func() {
		conn, err := c.Dial("tcp", dst)
		dialResult <- result{conn, err}
	}()
	select {
	case <-dialCtx.Done():
		ctxErr := fmt.Errorf("dial %s: %w", dst, dialCtx.Err())
		select {
		case r := <-dialResult:
			// Dial completed concurrently; discard the conn and honour cancellation.
			if r.conn != nil {
				r.conn.Close()
			}
		default:
			// Dial still in progress; disconnect to unblock c.Dial, then drain.
			c.Disconnect()
			go func() {
				if r := <-dialResult; r.conn != nil {
					r.conn.Close()
				}
			}()
		}
		return nil, ctxErr
	case r := <-dialResult:
		// Guard against the race where both cases become ready simultaneously.
		if err := dialCtx.Err(); err != nil {
			if r.conn != nil {
				r.conn.Close()
			}
			return nil, fmt.Errorf("dial %s: %w", dst, err)
		}
		return r.conn, r.err
	}
}

func (c *Connection) connectViaBastion(ctx context.Context, dst string, config *ssh.ClientConfig, agentClose func()) error {
	bastion, err := c.Bastion.Connection() //nolint:contextcheck
	if err != nil {
		return fmt.Errorf("create bastion connection: %w", err)
	}
	bastionSSH, ok := bastion.(*Connection)
	if !ok {
		return fmt.Errorf("%w: bastion connection is not an SSH connection", protocol.ErrNonRetryable)
	}
	c.Log().Debug("connecting to bastion", log.HostAttr(c), "bastion", net.JoinHostPort(c.Bastion.Address, strconv.Itoa(c.Bastion.Port)))
	if err := bastionSSH.Connect(ctx); err != nil {
		if errors.Is(err, hostkey.ErrHostKeyMismatch) {
			return fmt.Errorf("%w: bastion connect: %w", protocol.ErrNonRetryable, err)
		}
		return err
	}
	connected := false
	defer func() {
		if !connected {
			bastionSSH.Disconnect()
		}
	}()
	deadline := c.connectDeadline(ctx)
	bconn, err := bastionSSH.dialWithDeadline(ctx, deadline, dst)
	if err != nil {
		return fmt.Errorf("bastion dial: %w", err)
	}
	if !deadline.IsZero() {
		_ = bconn.SetDeadline(deadline)
	}
	recorder := newPreVersionRecorder(bconn)
	client, chans, reqs, err := ssh.NewClientConn(recorder, dst, config)
	agentClose()
	if err != nil {
		_ = bconn.Close()
		return recorder.annotate(classifyHandshakeError(err, "bastion client connect"))
	}
	if !deadline.IsZero() {
		_ = bconn.SetDeadline(time.Time{})
	}
	connected = true
	c.mu.Lock()
	c.client = ssh.NewClient(client, chans, reqs)
	c.bastion = bastionSSH
	c.startKeepalive()
	c.mu.Unlock()

	c.prewarmWindows(ctx)

	return nil
}

// prewarmWindows calls detectWindows with a short bounded context derived from
// ctx so that Connect does not block indefinitely on the OS probe. A cancelled
// or expired ctx causes the probe to be skipped entirely, leaving the cache
// empty (IsWindows will probe on first call instead).
func (c *Connection) prewarmWindows(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c.detectWindows(probeCtx)
}

// startKeepalive starts the keepalive goroutine. Caller must hold c.mu.
func (c *Connection) startKeepalive() {
	if c.options.KeepAliveInterval == nil || *c.options.KeepAliveInterval <= 0 {
		return
	}

	done := make(chan struct{})
	c.done = done
	go func() {
		ticker := time.NewTicker(*c.options.KeepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if !c.IsConnected() {
					return
				}
			case <-done:
				return
			}
		}
	}()
}

// dialNetwork returns the tcp network string based on the configured AddressFamily.
func (c *Connection) dialNetwork() string {
	switch c.sshConfig.AddressFamily {
	case "inet":
		return dialTCP4
	case "inet6":
		return dialTCP6
	default:
		return "tcp"
	}
}

// selectBindAddr picks the first global-unicast IP from addrs that matches the
// dial family: IPv4-only for "tcp4", IPv6-only for "tcp6", either for "tcp".
func selectBindAddr(addrs []net.Addr, family string) net.IP {
	for _, addr := range addrs {
		var candidate net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			candidate = v.IP
		case *net.IPAddr:
			candidate = v.IP
		}
		if candidate == nil || !candidate.IsGlobalUnicast() {
			continue
		}
		switch family {
		case dialTCP4:
			if candidate.To4() == nil {
				continue
			}
		case dialTCP6:
			if candidate.To4() != nil {
				continue
			}
		}
		return candidate
	}
	return nil
}

// resolveBindAddress parses c.sshConfig.BindAddress and checks it is compatible
// with the configured dial family. Returns nil (with a trace log) if the address
// is invalid or incompatible, so localAddr can fall through to BindInterface.
func (c *Connection) resolveBindAddress(ctx context.Context) net.IP {
	bindIP := net.ParseIP(c.sshConfig.BindAddress)
	if bindIP == nil {
		log.Trace(ctx, "BindAddress is not a valid IP, ignoring", "bind_address", c.sshConfig.BindAddress)
		return nil
	}
	switch c.dialNetwork() {
	case dialTCP4:
		if bindIP.To4() == nil {
			log.Trace(ctx, "BindAddress is IPv6 but AddressFamily is inet, ignoring", "bind_address", c.sshConfig.BindAddress)
			return nil
		}
	case dialTCP6:
		if bindIP.To4() != nil {
			log.Trace(ctx, "BindAddress is IPv4 but AddressFamily is inet6, ignoring", "bind_address", c.sshConfig.BindAddress)
			return nil
		}
	}
	log.Trace(ctx, "binding to BindAddress", "bind_address", c.sshConfig.BindAddress)
	return bindIP
}

// localAddr returns the local address to bind for outgoing connections based on
// BindAddress or BindInterface from the ssh config. Returns nil if neither is set.
func (c *Connection) localAddr(ctx context.Context) net.Addr {
	if c.sshConfig.BindAddress != "" {
		if bindIP := c.resolveBindAddress(ctx); bindIP != nil {
			return &net.TCPAddr{IP: bindIP}
		}
	}
	if c.sshConfig.BindInterface != "" {
		iface, err := net.InterfaceByName(c.sshConfig.BindInterface)
		if err != nil {
			log.Trace(ctx, "BindInterface not found, ignoring", "bind_interface", c.sshConfig.BindInterface, log.ErrorAttr(err))
			return nil
		}
		addrs, err := iface.Addrs()
		if err != nil {
			log.Trace(ctx, "failed to list addresses for BindInterface, ignoring", "bind_interface", c.sshConfig.BindInterface, log.ErrorAttr(err))
			return nil
		}
		ip := selectBindAddr(addrs, c.dialNetwork())
		if ip == nil {
			log.Trace(ctx, "no suitable address found for BindInterface, ignoring", "bind_interface", c.sshConfig.BindInterface)
			return nil
		}
		log.Trace(ctx, "binding to BindInterface address", "bind_interface", c.sshConfig.BindInterface, "addr", ip)
		return &net.TCPAddr{IP: ip}
	}
	return nil
}

// connectDeadline returns the earliest of the context deadline and the configured
// ConnectTimeout, or zero if neither is set.
func (c *Connection) connectDeadline(ctx context.Context) time.Time {
	var deadline time.Time
	if c.sshConfig.ConnectTimeout > 0 {
		deadline = time.Now().Add(c.sshConfig.ConnectTimeout)
	}
	if d, ok := ctx.Deadline(); ok && (deadline.IsZero() || d.Before(deadline)) {
		deadline = d
	}
	return deadline
}

// Connect opens the SSH connection.
func (c *Connection) Connect(ctx context.Context) error {
	c.mu.Lock()
	c.disconnect()
	c.mu.Unlock()

	c.SetDefaults(ctx)

	config, rawClose, err := c.clientConfig(ctx)
	var once sync.Once
	agentClose := func() { once.Do(rawClose) }
	defer agentClose()
	if err != nil {
		return fmt.Errorf("%w: create config: %w", protocol.ErrNonRetryable, err)
	}

	dst := net.JoinHostPort(c.Address, strconv.Itoa(c.Port))

	// Intentional behavior: ProxyCommand wins over a ProxyJump-derived bastion.
	// OpenSSH uses first-match semantics (whichever of ProxyCommand/ProxyJump
	// appears first in ssh_config wins), but directive order is not preserved by
	// the sshconfig parser, so that cannot be replicated here. In practice both
	// directives being set simultaneously is rare (they come from different Host
	// blocks) and ProxyCommand-wins is a safe default.
	// An explicitly-configured Bastion (not from ProxyJump) always takes priority.
	if c.sshConfig.ProxyCommand != "" && c.sshConfig.ProxyCommand != sshConfigNone && (c.Bastion == nil || c.bastionFromProxyJump) {
		return c.connectViaProxyCommand(ctx, dst, config, agentClose)
	}

	if c.Bastion != nil {
		return c.connectViaBastion(ctx, dst, config, agentClose)
	}

	deadline := c.connectDeadline(ctx)
	conn, err := (&net.Dialer{Deadline: deadline, LocalAddr: c.localAddr(ctx)}).DialContext(ctx, c.dialNetwork(), dst)
	if err != nil {
		return fmt.Errorf("ssh dial: %w", err)
	}
	if !deadline.IsZero() {
		_ = conn.SetDeadline(deadline)
	}
	recorder := newPreVersionRecorder(conn)
	ncc, chans, reqs, err := ssh.NewClientConn(recorder, dst, config)
	agentClose()
	if err != nil {
		_ = conn.Close()
		return recorder.annotate(classifyHandshakeError(err, "ssh dial"))
	}
	_ = conn.SetDeadline(time.Time{})
	c.mu.Lock()
	c.client = ssh.NewClient(ncc, chans, reqs)
	c.startKeepalive()
	c.mu.Unlock()

	c.prewarmWindows(ctx)

	return nil
}

func (c *Connection) pubkeySigner(agentSigners []ssh.Signer, key ssh.PublicKey) (ssh.Signer, error) {
	if len(agentSigners) == 0 {
		return nil, fmt.Errorf("%w: signer not found for public key", protocol.ErrNonRetryable)
	}

	for _, s := range agentSigners {
		if bytes.Equal(key.Marshal(), s.PublicKey().Marshal()) {
			c.Log().Debug("signer for public key available in ssh agent")
			return s, nil
		}
	}

	return nil, fmt.Errorf("%w: the provided key is a public key and is not known by agent", protocol.ErrNonRetryable)
}

// pkeySigner returns a signer for the key at path. The second return value is
// true when the signer is agent-backed and must not be stored in signerCache.
func (c *Connection) pkeySigner(ctx context.Context, agentSigners []ssh.Signer, path string) (ssh.Signer, bool, error) {
	path, err := homedir.ExpandFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("expand keyfile path: %w", err)
	}
	log.Trace(ctx, "checking identity file", log.KeyFile, path)
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, false, fmt.Errorf("%w: read identity file %s: %w", protocol.ErrNonRetryable, path, err)
	}

	pubKey, _, _, _, err := ssh.ParseAuthorizedKey(key)
	if err == nil {
		log.Trace(ctx, "file is a public key", log.KeyFile, path)
		s, err := c.pubkeySigner(agentSigners, pubKey)
		return s, err == nil, err
	}

	signer, err := ssh.ParsePrivateKey(key)
	if err == nil {
		c.Log().Debug("using an unencrypted private key", log.KeyFile, path)
		return signer, false, nil
	}

	if errors.As(err, new(*ssh.PassphraseMissingError)) { //nolint:nestif
		c.Log().Debug("key is encrypted", log.KeyFile, path)

		if len(agentSigners) > 0 {
			if signer, _, err := c.pkeySigner(ctx, agentSigners, path+".pub"); err == nil {
				return signer, true, nil
			}
		}

		if c.sshConfig.BatchMode.IsTrue() {
			return nil, false, skipCache(fmt.Errorf("%w: batch mode enabled: skipping encrypted key %s", protocol.ErrNonRetryable, path))
		}

		if c.PasswordCallback != nil {
			log.Trace(ctx, "asking for a password to decrypt key", log.KeyFile, path)
			pass, err := c.PasswordCallback()
			if err != nil {
				return nil, false, skipCache(fmt.Errorf("%w: failed to get password: %w", protocol.ErrNonRetryable, err))
			}
			signer, err := ssh.ParsePrivateKeyWithPassphrase(key, []byte(pass))
			if err != nil {
				return nil, false, skipCache(fmt.Errorf("%w: encrypted key %s decoding failed: %w", protocol.ErrNonRetryable, path, err))
			}
			return signer, false, nil
		}
		return nil, false, skipCache(fmt.Errorf("%w: encrypted key %s: no password callback", protocol.ErrNonRetryable, path))
	}

	return nil, false, fmt.Errorf("%w: can't parse keyfile: %s: %w", protocol.ErrNonRetryable, path, err)
}

// StartProcess executes a command on the remote host and uses the passed in streams for stdin, stdout and stderr. It returns a Waiter with a .Wait() function that
// blocks until the command finishes and returns an error if the exit code is not zero.
//
// Starting the command and waiting for it are bounded by ctx even when the
// connection has gone silent. If ctx is done before the command ends, the
// command is interrupted, and if it has not ended after a short grace period
// Wait returns ctx's error. On that path, and when StartProcess itself
// returns an error with ctx done, the goroutines copying the command's
// streams can still be running: they are cut loose from stdout and stderr
// first, and stop reading stdin at its next read, but a read or write already
// in progress cannot be interrupted. A caller that recycles or closes any of
// the three streams must therefore not do so after a context error from
// either.
func (c *Connection) StartProcess(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) (protocol.Waiter, error) {
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()

	if client == nil {
		return nil, errNotConnected
	}

	session, err := newSession(ctx, client)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("create ssh session: %w", err)
		}
		log.Trace(ctx, "ssh session creation failed, attempting reconnect", log.HostAttr(c), log.KeyError, err)
		c.mu.Lock()
		c.disconnect()
		c.mu.Unlock()
		reconnErr := c.Connect(ctx)
		if reconnErr != nil {
			return nil, fmt.Errorf("reconnect after session creation failure: %w", reconnErr)
		}
		c.mu.Lock()
		client = c.client
		c.mu.Unlock()
		if client == nil {
			return nil, errNotConnected
		}
		session, err = newSession(ctx, client)
		if err != nil {
			return nil, fmt.Errorf("create ssh session: %w", err)
		}
	}

	if stdin != nil {
		session.Stdin = ctxReader{ctx: ctx, reader: stdin}
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	outW := &detachableWriter{w: stdout}
	errW := &detachableWriter{w: stderr}
	session.Stdout = outW
	session.Stderr = errW

	if err := startSession(ctx, session, cmd, outW, errW); err != nil {
		return nil, fmt.Errorf("start session: %w", err)
	}

	return newSessionWaiter(ctx, session, outW, errW), nil
}

// setupInteractivePTY configures a PTY on the session for a file-backed stdin
// and returns the raw-mode restore function. It sets the local terminal to raw
// mode so that keystrokes are forwarded unmodified.
func setupInteractivePTY(session *ssh.Session, inF *os.File) (func(), error) {
	stdinFD := int(inF.Fd())
	old, err := term.MakeRaw(stdinFD)
	if err != nil {
		return nil, fmt.Errorf("make local terminal raw: %w", err)
	}

	width, height, err := term.GetSize(stdinFD)
	if err != nil {
		_ = term.Restore(stdinFD, old)
		return nil, fmt.Errorf("get terminal size: %w", err)
	}

	modes := ssh.TerminalModes{ssh.ECHO: 1}
	if err := session.RequestPty("xterm", height, width, modes); err != nil {
		_ = term.Restore(stdinFD, old)
		return nil, fmt.Errorf("request pty: %w", err)
	}

	return func() { _ = term.Restore(stdinFD, old) }, nil
}

// prepareSessionInput wires stdin to the session. If stdin is a terminal
// *os.File a PTY is requested and a raw-mode restore function is returned;
// otherwise the reader is used as-is and the restore is a no-op.
//
// tty is that terminal when a PTY was requested and nil otherwise, so a caller
// can tell whether the remote end has a line discipline to interpret control
// characters and resizes -- and measure the right terminal, which need not be
// os.Stdin.
func prepareSessionInput(session *ssh.Session, stdin io.Reader) (input io.Reader, tty *os.File, restore func(), err error) {
	restore = func() {}
	inF, ok := stdin.(*os.File)
	if !ok {
		return stdin, nil, restore, nil
	}
	if term.IsTerminal(int(inF.Fd())) {
		restore, err = setupInteractivePTY(session, inF)
		if err != nil {
			return nil, nil, nil, err
		}
		tty = inF
	}
	return inF, tty, restore, nil
}

// defaultInteractiveStreams replaces nil streams with the process's standard
// streams so that callers can safely pass nil for any stream they don't need
// to redirect.
func defaultInteractiveStreams(stdin io.Reader, stdout, stderr io.Writer) (io.Reader, io.Writer, io.Writer) {
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	return stdin, stdout, stderr
}

// ExecInteractive executes a command on the host and passes stdin/stdout/stderr as-is to the session.
// The session is closed when ctx is cancelled. Nil streams default to os.Stdin/os.Stdout/os.Stderr.
func (c *Connection) ExecInteractive(ctx context.Context, cmd string, stdin io.Reader, stdout, stderr io.Writer) error {
	stdin, stdout, stderr = defaultInteractiveStreams(stdin, stdout, stderr)
	c.mu.Lock()
	client := c.client
	c.mu.Unlock()
	if client == nil {
		return errNotConnected
	}
	session, err := client.NewSession()
	if err != nil {
		return fmt.Errorf("ssh new session: %w", err)
	}
	defer session.Close()

	// Close the session when the context is done, but also stop watching when
	// the function returns normally so that the goroutine does not leak.
	watchDone := make(chan struct{})
	defer close(watchDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = session.Close()
		case <-watchDone:
		}
	}()

	session.Stdout = stdout
	session.Stderr = stderr

	input, tty, restoreTerm, err := prepareSessionInput(session, stdin)
	if err != nil {
		return err
	}
	defer restoreTerm()

	stdinpipe, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("get stdin pipe: %w", err)
	}
	go func() {
		_, _ = io.Copy(stdinpipe, input)
	}()

	cancel := captureSignals(ctx, stdinpipe, session, tty)
	defer cancel()

	if cmd == "" {
		err = session.Shell()
	} else {
		err = session.Start(cmd)
	}
	if err != nil {
		return fmt.Errorf("start ssh session: %w", err)
	}

	if err := session.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err() //nolint:wrapcheck // context error is the real cause
		}
		return fmt.Errorf("ssh session wait: %w", err)
	}

	return nil
}

// ParseSSHPrivateKey is a convenience utility to parses a private key and
// return []ssh.AuthMethod to be used in SSH{} AuthMethods field. This
// way you can avoid importing golang.org/x/crypto/ssh in your code
// and handle the passphrase prompt in a callback function.
func ParseSSHPrivateKey(key []byte, callback PasswordCallback) ([]ssh.AuthMethod, error) {
	signer, err := ssh.ParsePrivateKey(key)
	if err == nil {
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	}
	if _, ok := errors.AsType[*ssh.PassphraseMissingError](err); !ok {
		return nil, fmt.Errorf("failed to parse key: %w", err)
	}
	if callback == nil {
		return nil, fmt.Errorf("key is encrypted and no callback provided: %w", err)
	}
	pass, err := callback()
	if err != nil {
		return nil, fmt.Errorf("failed to get passphrase: %w", err)
	}
	signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(pass))
	if err != nil {
		return nil, fmt.Errorf("failed to parse key with passphrase: %w", err)
	}
	return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
}

// DefaultPasswordCallback is a default implementation for PasswordCallback.
func DefaultPasswordCallback() (string, error) {
	fmt.Print("Enter passphrase: ")
	pass, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return "", fmt.Errorf("failed to read password: %w", err)
	}
	return string(pass), nil
}
