// Package irc implements an IRC connection for Convos.
package irc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/convos-chat/convos/pkg/core"
	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"
)

// Connection errors.
var (
	ErrNotConnected        = errors.New("not connected")
	ErrDoesNotWantConnect  = errors.New("does not want to be connected")
	ErrNoTarget            = errors.New("cannot send message without a target")
	ErrChannelRequired     = errors.New("channel is required")
	ErrUnknownConversation = errors.New("unknown conversation")
)

// defaultNickFromEmail derives an IRC nick from an email address by taking
// the local part and replacing non-word characters with underscores.
func defaultNickFromEmail(email string) string {
	if idx := strings.Index(email, "@"); idx > 0 {
		nick := email[:idx]
		return strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
				return r
			}
			return '_'
		}, nick)
	}
	return guestNick
}

// userModeChars are IRC mode characters that target a specific user (nick) in a channel.
const userModeChars = "ovhaq"

// convosURL identifies Convos to IRC servers (QUIT/realname)
const convosURL = "https://convos.chat"

// cmdError is the IRC ERROR command.
const cmdError = "ERROR"

// maxIRCLineBytes is the maximum length of a single IRC protocol line
// including the trailing CRLF per RFC 1459 / RFC 2812.
const maxIRCLineBytes = 512

// maxIRCUserHostReserve reserves bytes for the "!user@host" portion of the
// prefix an IRC server prepends when relaying messages to other users
// (max username including leading '~' plus RFC 2812 max hostname of 63 bytes).
const maxIRCUserHostReserve = 1 + 12 + 1 + 63

// maxIRCPayloadLen returns the maximum safe byte length for the message text
// of a PRIVMSG to target so the relayed line fits within maxIRCLineBytes:
// ":<nick>!<user>@<host> PRIVMSG <target> :<message>\r\n"
func maxIRCPayloadLen(nick, target string) int {
	overhead := 1 + len(nick) + maxIRCUserHostReserve + 1 + len("PRIVMSG ") + len(target) + len(" :\r\n")
	return max(maxIRCLineBytes-overhead, 1)
}

// isASCIIAlnum reports whether b is an ASCII letter or digit.
func isASCIIAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// ircUserInfo computes the username and real name for the IRC USER command
// the username is the connection URL username, falling back to the nick
// A leading non-alphanumeric character is
// replaced with "x" he real name advertises Convos, optionally prefixed by the
// "realname" query parameter. It returns the username and the real name.
func ircUserInfo(urlUser, nick, realnameParam string) (string, string) {
	user := urlUser
	if user == "" {
		user = nick
	}
	if user != "" && !isASCIIAlnum(user[0]) {
		user = "x" + user[1:]
	}
	realname := convosURL
	if realnameParam != "" {
		realname = realnameParam + " via " + convosURL
	}
	return user, realname
}

// guestNick is the fallback nick when no nick can be determined.
const guestNick = "guest"

// listCache stores cached LIST results for channel discovery.
type listCache struct {
	conversations map[string]listEntry // keyed by channel name
	done          bool
	ts            time.Time
}

// listEntry represents a single channel from a LIST response.
type listEntry struct {
	Name           string `json:"name"`
	ConversationID string `json:"conversation_id"`
	NUsers         int    `json:"n_users"`
	Topic          string `json:"topic"`
}

// Connection represents a connection to an IRC server.
type Connection struct {
	*core.BaseConnection
	mu   sync.RWMutex
	nick string

	// IRC client
	client *ircevent.Connection

	// Buffers for accumulating multi-message IRC replies
	namesBuffer map[string][]core.Participant // channel -> participants
	whoisBuffer map[string]*core.WhoisData    // nick -> whois data
	listBuf     listCache                     // cached LIST results

	// Pending mode queries: channel -> original WebSocket request ID.
	// When RPL_CHANNELMODEIS (324) arrives, the handler emits a SentEvent
	// carrying this ID so the frontend callback fires via normal ID-matching.
	modeWaiters waiterMap[any]

	// Pending names queries: channel -> original WebSocket request ID.
	// When RPL_ENDOFNAMES (366) arrives, the handler emits a SentEvent
	// carrying this ID so the frontend callback fires via normal ID-matching.
	namesWaiters waiterMap[any]

	// Pending /ignore WHOIS lookups: lowercase nick → original nick casing.
	// When RPL_ENDOFWHOIS (318) arrives for a waiter, the handler builds the
	// *!ident@host mask from the whois buffer, stores it on the user, and
	// removes the entry from the map.
	ignoreWaiters map[string]string

	// Pending /whois lookups triggered from a conversation: lowercase nick → conversation ID.
	// When RPL_ENDOFWHOIS (318) arrives, the response is routed to that conversation
	// instead of falling back to the server log.
	whoisWaiters waiterMap[string]

	// nickFixBase is set when we need to auto-rename after a collision.
	// It holds the base nick we are trying to restore ("nick", then "nick_",
	// etc.) and is cleared on any successful own-nick change.
	nickFixBase string

	// stopReconnect signals reconnectLoop to stop retrying.
	stopReconnect chan struct{}

	// For testing
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// NewConnection creates a new IRC connection.
func NewConnection(rawURL string, user *core.User) *Connection {
	// Inject ?nick= from email before BaseConnection parses the URL.
	// This must happen before core.NewBaseConnection is called.
	if u, err := url.Parse(rawURL); err == nil && u.Query().Get(fieldNick) == "" && user != nil {
		nick := defaultNickFromEmail(user.Email())
		q := u.Query()
		q.Set(fieldNick, nick)
		u.RawQuery = q.Encode()
		rawURL = u.String()
	}
	return &Connection{
		BaseConnection: core.NewBaseConnection(rawURL, user),
		namesBuffer:    make(map[string][]core.Participant),
		whoisBuffer:    make(map[string]*core.WhoisData),
		ignoreWaiters:  make(map[string]string),
	}
}

// Connect initiates an IRC connection.
func (c *Connection) Connect() error {
	c.mu.Lock()

	slog.Info("Attempting to connect", "url", c.URL().String())
	state := c.State()
	if state == core.StateConnected || state == core.StateConnecting {
		c.mu.Unlock()
		return nil
	}

	if c.WantedState() != core.StateConnected {
		c.mu.Unlock()
		return ErrDoesNotWantConnect
	}

	c.SetState(core.StateConnecting)

	// Stop any pending reconnect loop. Use select to avoid closing an already
	// closed channel (Disconnect leaves a pre-closed channel to short-circuit
	// any reconnect loop that fires after it).
	if c.stopReconnect != nil {
		select {
		case <-c.stopReconnect:
			// already closed; nothing to do
		default:
			close(c.stopReconnect)
		}
	}
	c.stopReconnect = make(chan struct{})

	url := c.URL()
	c.emitState(core.StateConnecting, fmt.Sprintf("Connecting to %s.", url.Host))

	// Get nickname and other config while holding the lock.
	// Use NickFromURL() directly (not Nick()) to avoid a self-deadlock:
	// Connect() holds c.mu.Lock(), and Nick() would try to c.mu.RLock().
	// NickFromURL() uses BaseConnection.mu (a separate mutex) and is safe here.
	nick := c.NickFromURL()
	host := url.Host
	useTLS := url.Scheme == "ircs"
	if tlsParam := url.Query().Get("tls"); tlsParam != "" {
		useTLS = tlsParam != "0"
	} else if !useTLS {
		useTLS = true
	}
	dialContext := c.DialContext

	var urlUser, urlPass string
	if url.User != nil {
		urlUser = url.User.Username()
		urlPass, _ = url.User.Password()
	}

	saslMech := strings.ToUpper(url.Query().Get("sasl"))

	ircUser, realname := ircUserInfo(urlUser, nick, url.Query().Get("realname"))

	c.client = &ircevent.Connection{
		Server:        host,
		Nick:          nick,
		User:          ircUser,
		RealName:      realname,
		UseTLS:        useTLS,
		ReconnectFreq: 0,
		QuitMessage:   "Bye!",
		Debug:         false,
		DialContext:   dialContext,
	}

	// WEBIRC support via profile
	if profile := c.Profile(); profile != nil {
		if webircPass := profile.WebircPassword(); webircPass != "" {
			remoteAddr := c.User().RemoteAddress()
			hostname := remoteAddr
			// Try to resolve hostname, but don't block too long or fail hard
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if names, err := net.DefaultResolver.LookupAddr(ctx, remoteAddr); err == nil && len(names) > 0 {
				hostname = strings.TrimSuffix(names[0], ".")
			}
			c.client.WebIRC = []string{webircPass, "convos", hostname, remoteAddr}
		}
	}

	c.client.RequestCaps = []string{"message-tags", "server-time", "multi-prefix", "userhost-in-names", "extended-join"}

	if saslMech == "PLAIN" || saslMech == "EXTERNAL" {
		saslLogin := urlUser
		if saslLogin == "" {
			saslLogin = nick
		}
		c.client.UseSASL = true
		c.client.SASLMech = saslMech
		c.client.SASLLogin = saslLogin
		c.client.SASLPassword = urlPass
		c.client.SASLOptional = true
		c.client.RequestCaps = append(c.client.RequestCaps, "sasl")
	} else if urlPass != "" {
		c.client.Password = urlPass
	}

	if useTLS {
		tlsVerify := url.Query().Get("tls_verify") == "1"
		c.client.TLSConfig = &tls.Config{
			InsecureSkipVerify: !tlsVerify, //nolint:gosec // Allow user to connect to local irc servers with self-signed certs by disabling verification
		}
	}

	// Set up callbacks before releasing lock and connecting.

	c.client.AddConnectCallback(func(msg ircmsg.Message) {
		currentNick := c.client.CurrentNick()
		desiredNick := c.Nick()

		c.mu.Lock()
		c.SetState(core.StateConnected)
		c.nick = currentNick
		c.mu.Unlock()

		c.client.ClearCallback(ircevent.ERR_NICKNAMEINUSE)
		c.client.AddCallback(ircevent.ERR_NICKNAMEINUSE, func(m ircmsg.Message) {
			c.handleNickInUse(m)
		})

		// If the server assigned a different nick (collision resolved by the
		// library with its counter suffix), start the auto-fix rename sequence.
		if !strings.EqualFold(currentNick, desiredNick) {
			correctNick := desiredNick + "_"
			c.mu.Lock()
			c.nickFixBase = desiredNick
			c.mu.Unlock()
			c.emitEvent(&core.StateConnectionEvent{
				State:   core.StateConnected,
				Message: fmt.Sprintf("Nick %s is in use, trying %s.", desiredNick, correctNick),
			})
			if err := c.client.Send("NICK", correctNick); err != nil {
				c.LogServerError(fmt.Sprintf("Failed to send NICK: %s", err))
			}
		}

		// Store acknowledged capabilities and SASL status
		caps := c.client.AcknowledgedCaps()
		if len(caps) > 0 {
			capList := make([]string, 0, len(caps))
			for k := range caps {
				capList = append(capList, k)
			}
			c.SetInfo("capabilities", capList)
		}

		connURL := c.URL()
		saslMech := strings.ToUpper(connURL.Query().Get("sasl"))
		if saslMech != "" {
			_, saslAcked := caps["sasl"]
			c.SetInfo("authenticated", saslAcked)
		}

		c.emitState(core.StateConnected, fmt.Sprintf("Connected to %s.", connURL.Host))
		c.emitInfo()

		// Execute on-connect commands
		cmds := c.OnConnectCommands()
		for _, cmd := range cmds {
			c.executeCommand(cmd)
		}

		// Rejoin saved channels and collect frozen private conversation nicks for ISON
		var isonNicks []string
		for _, conv := range c.Conversations() {
			name := conv.Name()
			if strings.HasPrefix(name, "#") || strings.HasPrefix(name, "&") {
				err := c.client.Join(name)
				if err != nil {
					c.LogServerError(fmt.Sprintf("Failed to rejoin channel %s: %s", name, err))
				}
			} else if conv.Frozen() != "" {
				isonNicks = append(isonNicks, name)
			}
		}

		// Send ISON to check if private conversation nicks are online
		if len(isonNicks) > 0 {
			if err := c.client.Send("ISON", strings.Join(isonNicks, " ")); err != nil {
				c.LogServerError(fmt.Sprintf("Failed to check online status: %s", err))
			}
		}
	})

	c.client.AddDisconnectCallback(func(msg ircmsg.Message) {
		c.SetState(core.StateDisconnected)
		wantConnect := c.WantedState() == core.StateConnected
		disconnectMsg := fmt.Sprintf("Disconnected from %s.", c.URL().Host)
		c.emitState(core.StateDisconnected, disconnectMsg)
		c.LogServerError(disconnectMsg)

		// Freeze all conversations
		for _, conv := range c.Conversations() {
			conv.SetFrozen("Disconnected.")
			c.emitEvent(&core.StateFrozenEvent{
				ConversationID: conv.ID(),
				Frozen:         conv.Frozen(),
			})
		}

		if wantConnect {
			go c.reconnectLoop()
		}
	})

	c.client.AddCallback("PRIVMSG", func(msg ircmsg.Message) {
		c.handleMessage(msg, core.MessageTypePrivate)
	})

	c.client.AddCallback("NOTICE", func(msg ircmsg.Message) {
		c.handleMessage(msg, core.MessageTypeNotice)
	})

	c.client.AddCallback("TAGMSG", func(msg ircmsg.Message) {
		c.handleTagMsg(msg)
	})

	c.client.AddCallback("JOIN", func(msg ircmsg.Message) {
		c.handleJoin(msg)
	})

	c.client.AddCallback("PART", func(msg ircmsg.Message) {
		c.handlePart(msg)
	})

	c.client.AddCallback("QUIT", func(msg ircmsg.Message) {
		c.handleQuit(msg)
	})

	c.client.AddCallback("NICK", func(msg ircmsg.Message) {
		c.handleNick(msg)
	})

	c.client.AddCallback("KICK", func(msg ircmsg.Message) {
		c.handleKick(msg)
	})

	c.client.AddCallback("INVITE", func(msg ircmsg.Message) {
		c.handleInvite(msg)
	})

	c.client.AddCallback("TOPIC", func(msg ircmsg.Message) {
		c.handleTopic(msg)
	})

	c.client.AddCallback("MODE", func(msg ircmsg.Message) {
		c.handleMode(msg)
	})

	// Numeric callbacks are registered through addNumericCallback so that
	// every numeric without a dedicated handler can be routed to the
	// fallback handler below, like the Perl implementation does.
	handledNumerics := make(map[string]bool)
	addNumericCallback := func(code string, cb func(ircmsg.Message)) {
		handledNumerics[code] = true
		c.client.AddCallback(code, cb)
	}

	addNumericCallback(ircevent.RPL_WELCOME, func(msg ircmsg.Message) {
		c.handleWelcome(msg)
	})

	addNumericCallback(ircevent.RPL_ISUPPORT, func(msg ircmsg.Message) {
		c.handleISupport(msg)
	})

	addNumericCallback(ircevent.RPL_TOPIC, func(msg ircmsg.Message) {
		c.handleTopicReply(msg)
	})

	addNumericCallback(ircevent.RPL_TOPICTIME, func(msg ircmsg.Message) {
		c.handleTopicWhoTime(msg)
	})

	// Add handler for user mode (RPL_UMODEIS / 221)
	addNumericCallback(ircevent.RPL_UMODEIS, func(msg ircmsg.Message) {
		c.handleUserModeIs(msg)
	})

	for _, code := range []string{
		ircevent.RPL_YOURHOST, ircevent.RPL_CREATED, ircevent.RPL_MYINFO,
		ircevent.RPL_MOTD, ircevent.RPL_MOTDSTART, ircevent.RPL_ENDOFMOTD,
		ircevent.RPL_SASLSUCCESS, ircevent.ERR_SASLFAIL, ircevent.ERR_SASLTOOLONG,
		ircevent.ERR_SASLABORTED, ircevent.ERR_SASLALREADY, ircevent.RPL_SASLMECHS,
	} {
		addNumericCallback(code, func(msg ircmsg.Message) {
			c.handleNotice(msg)
		})
	}

	addNumericCallback(ircevent.RPL_CHANNELMODEIS, func(msg ircmsg.Message) {
		c.handleChannelModeIs(msg)
	})

	addNumericCallback(ircevent.RPL_NAMREPLY, func(msg ircmsg.Message) {
		c.handleNamesReply(msg)
	})

	addNumericCallback(ircevent.RPL_ENDOFNAMES, func(msg ircmsg.Message) {
		c.handleEndOfNames(msg)
	})

	// WHOIS response numerics
	for _, code := range []string{
		ircevent.RPL_WHOISUSER, ircevent.RPL_WHOISSERVER, ircevent.RPL_WHOISIDLE,
		ircevent.RPL_WHOISCHANNELS, ircevent.RPL_WHOISCERTFP, ircevent.RPL_AWAY,
		ircevent.RPL_WHOISACCOUNT, ircevent.RPL_WHOISSECURE,
	} {
		addNumericCallback(code, func(msg ircmsg.Message) {
			c.handleWhoisReply(code, msg)
		})
	}
	addNumericCallback(ircevent.RPL_ENDOFWHOIS, func(msg ircmsg.Message) {
		c.handleEndOfWhois(msg)
	})

	addNumericCallback(ircevent.RPL_ISON, func(msg ircmsg.Message) {
		c.handleIsonReply(msg)
	})

	// LIST response accumulation
	addNumericCallback(ircevent.RPL_LIST, func(msg ircmsg.Message) {
		c.handleListReply(msg)
	})
	addNumericCallback(ircevent.RPL_LISTEND, func(msg ircmsg.Message) {
		c.handleListEnd()
	})

	// Common IRC error numerics — surface them so the user gets feedback
	// when a command fails (e.g., "You're not channel operator").
	for _, code := range []string{
		ircevent.ERR_NOSUCHNICK, ircevent.ERR_NOSUCHSERVER, ircevent.ERR_NOSUCHCHANNEL,
		ircevent.ERR_CANNOTSENDTOCHAN, ircevent.ERR_TOOMANYCHANNELS, ircevent.ERR_TOOMANYTARGETS,
		ircevent.ERR_UNKNOWNCOMMAND, ircevent.ERR_NEEDMOREPARAMS,
		ircevent.ERR_USERNOTINCHANNEL, ircevent.ERR_NOTONCHANNEL, ircevent.ERR_USERONCHANNEL,
		ircevent.ERR_CHANNELISFULL, ircevent.ERR_UNKNOWNMODE,
		ircevent.ERR_INVITEONLYCHAN, ircevent.ERR_BANNEDFROMCHAN, ircevent.ERR_BADCHANNELKEY,
		ircevent.ERR_BADCHANMASK, ircevent.ERR_BANLISTFULL,
		ircevent.ERR_NOPRIVILEGES, ircevent.ERR_CHANOPRIVSNEEDED, ircevent.ERR_UNIQOPPRIVSNEEDED,
		ircevent.ERR_NOOPERHOST, ircevent.ERR_PASSWDMISMATCH,
	} {
		addNumericCallback(code, func(msg ircmsg.Message) {
			c.handleErrorReply(msg)
		})
	}

	// Route every numeric without a dedicated handler to the fallback, like
	// the Perl implementation's _irc_event_fallback. Without this, messages
	// such as "468 Your username is not valid" during registration are
	// silently dropped and the user never learns why the connection failed.
	// ERR_NICKNAMEINUSE is excluded: the library resolves it during
	// registration and handleNickInUse is registered after welcome.
	handledNumerics[ircevent.ERR_NICKNAMEINUSE] = true
	for i := 1; i <= 999; i++ {
		code := fmt.Sprintf("%03d", i)
		if handledNumerics[code] {
			continue
		}
		c.client.AddCallback(code, func(msg ircmsg.Message) {
			c.handleFallback(code, msg)
		})
	}

	// ERROR and WALLOPS reach the user through the same fallback in Perl.
	for _, cmd := range []string{cmdError, "WALLOPS"} {
		c.client.AddCallback(cmd, func(msg ircmsg.Message) {
			c.handleFallback(cmd, msg)
		})
	}

	client := c.client
	c.mu.Unlock()

	// Connect to server (without holding the lock).
	// We do NOT call client.Loop() here: ircevent's Loop() implements its own
	// reconnection loop that conflicts with convos' reconnectLoop(). Instead,
	// convos drives all reconnection via reconnectLoop() which loops internally
	// with exponential backoff until the network comes back.
	if err := client.Connect(); err != nil {
		c.SetState(core.StateDisconnected)
		errMsg := fmt.Sprintf("Could not connect to %s: %s", host, err)
		c.emitState(core.StateDisconnected, errMsg)
		c.LogServerError(errMsg)
		return err
	}

	return nil
}

// Disconnect closes the IRC connection.
func (c *Connection) Disconnect() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Stop any pending reconnect loop and leave a pre-closed channel so that
	// any reconnectLoop spawned by the subsequent disconnect callback also
	// exits immediately (receiving from a nil channel blocks forever).
	if c.stopReconnect != nil {
		select {
		case <-c.stopReconnect:
			// already closed; nothing to do
		default:
			close(c.stopReconnect)
		}
	}
	stopped := make(chan struct{})
	close(stopped)
	c.stopReconnect = stopped

	state := c.State()
	if state == core.StateDisconnected || state == core.StateDisconnecting {
		return nil
	}

	c.SetState(core.StateDisconnecting)

	if c.client != nil && c.client.Connected() {
		c.client.Quit()
	}

	c.SetState(core.StateDisconnected)
	return nil
}

// LogServerError logs an error message to the server log (visible in UI).
func (c *Connection) LogServerError(message string) {
	convID := ""
	conv := c.GetConversation(convID)
	if conv == nil {
		conv = core.NewConversationWithID("", c.Name(), c)
		c.AddConversation(conv)
	}

	ts := time.Now().Unix()
	event := &core.MessageEvent{
		ConversationID: convID,
		From:           c.URL().Host,
		Message:        message,
		Type:           core.MessageTypeError,
	}
	event.TS = time.Unix(ts, 0).Format(time.RFC3339)
	c.emitEvent(event)
	c.persistMessage(convID, c.URL().Host, message, "error", false, ts, "", "", "")
}

// Nick returns the current IRC nickname.
func (c *Connection) Nick() string {
	c.mu.RLock()
	if c.nick != "" {
		c.mu.RUnlock()
		return c.nick
	}
	c.mu.RUnlock()

	// NickFromURL is always populated for IRC connections because NewConnection
	// injects ?nick= from the user's email. The email fallback below is
	// defensive and covers edge cases (e.g. manually constructed connections).
	if nick := c.NickFromURL(); nick != guestNick {
		return nick
	}
	if c.User() != nil {
		return defaultNickFromEmail(c.User().Email())
	}
	return guestNick
}

// Send sends a message or command to a target (channel or user).
// Messages starting with "/" are interpreted as IRC commands.
// requestID is an optional WebSocket request ID threaded to async IRC handlers
// (e.g. /names, /mode, /list) so responses can be matched back to the request.
// Pass nil when not applicable.
func (c *Connection) Send(target, message string, requestID any) error {
	// Handle IRC commands (messages starting with /) — some commands like
	// /connect and /reconnect must work even when disconnected.
	if strings.HasPrefix(message, "/") {
		return c.handleCommand(target, message[1:], requestID)
	}

	c.mu.RLock()
	if c.State() != core.StateConnected || c.client == nil {
		c.mu.RUnlock()
		return ErrNotConnected
	}
	c.mu.RUnlock()

	if target == "" {
		return ErrNoTarget
	}

	// Allow "NickServ: identify password" style shorthand: strip the service
	// account prefix and redirect to that target.
	if profile := c.Profile(); profile != nil {
		target, message = applyServiceAccountPrefix(profile.ServiceAccounts(), target, message)
	}

	return c.sendPrivmsg(target, message)
}

// sendPrivmsg splits message to fit within the IRC relayed line limit and the
// connection profile's MaxMessageLength, sends each chunk, emits/persists what
// was actually sent, and warns the user if MaxBulkMessageSize truncated output.
func (c *Connection) sendPrivmsg(target, message string) error {
	maxLen := maxIRCPayloadLen(c.Nick(), target)
	var messages []string
	var truncated bool
	if profile := c.Profile(); profile != nil {
		if profileMax := profile.MaxMessageLength(); profileMax > 0 && profileMax < maxLen {
			maxLen = profileMax
		}
		messages, truncated = profile.SplitMessageWithLimit(message, maxLen)
	} else {
		var fallback core.ConnectionProfile
		messages, truncated = fallback.SplitMessageWithLimit(message, maxLen)
	}

	for _, msg := range messages {
		if err := c.client.Privmsg(target, msg); err != nil {
			return err
		}
		c.emitSentMessage(target, msg, core.MessageTypePrivate)
	}

	if truncated {
		convID := strings.ToLower(target)
		warning := fmt.Sprintf("Message was truncated to %d lines (max bulk message size).", len(messages))
		ts := time.Now().Unix()
		event := &core.MessageEvent{
			ConversationID: convID,
			From:           c.URL().Host,
			Message:        warning,
			Type:           core.MessageTypeError,
		}
		event.TS = time.Unix(ts, 0).Format(time.RFC3339)
		c.emitEvent(event)
		c.persistMessage(convID, c.URL().Host, warning, core.MessageTypeError, false, ts, "", "", "")
	}
	return nil
}

// SetNick sets the current nickname.
func (c *Connection) SetNick(nick string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nick = nick
}

// reconnectLoop retries connection with exponential backoff until success or
// the user explicitly disconnects. Unlike the old single-shot design, this
// loops internally so that transient network outages (hours-long, overnight)
// are handled: once the network comes back, the next attempt succeeds.
func (c *Connection) reconnectLoop() {
	const (
		minDelay = 2 * time.Second
		maxDelay = 5 * time.Minute
	)

	delay := minDelay

	for {
		c.emitState(core.StateQueued, fmt.Sprintf("Reconnecting in %s.", delay.Truncate(time.Second)))

		// Read the current stop channel under lock (Connect/Disconnect swap it
		// under c.mu). We re-read each iteration on purpose: this loop's own
		// Connect() call replaces the channel, so capturing once would make the
		// loop self-cancel on its second iteration.
		c.mu.RLock()
		stop := c.stopReconnect
		c.mu.RUnlock()

		select {
		case <-time.After(delay):
		case <-stop:
			return
		}

		if c.WantedState() != core.StateConnected {
			return
		}

		err := c.Connect()
		if err == nil {
			// Connected successfully; reconnectLoop is done.
			return
		}

		// Backoff for next attempt.
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
}

// openConversation creates (or retrieves) a private conversation and emits a
// frozen-state event so the frontend adds it to the sidebar.
func (c *Connection) openConversation(nick string) error {
	convID := strings.ToLower(nick)
	conv := c.GetConversation(convID)
	if conv == nil {
		conv = core.NewConversation(convID, c)
		c.AddConversation(conv)
	}
	event := &core.StateFrozenEvent{
		ConversationID: conv.ID(),
		Frozen:         conv.Frozen(),
		Name:           conv.Name(),
		Topic:          conv.Topic(),
		Unread:         conv.Unread(),
	}
	c.emitEvent(event)
	c.saveState()
	return nil
}

// saveState persists the connection (including conversations) to the backend.
func (c *Connection) saveState() {
	if err := c.User().Core.Backend.SaveConnection(c); err != nil {
		c.emitEvent(&core.MessageEvent{
			From:    c.Name(),
			Message: "Failed to save connection state: " + err.Error(),
			Type:    core.MessageTypeError,
		})
	}
}

// emitSentMessage emits a message event for a message the user sent,
// so the frontend can display it. IRC servers don't echo your own messages back.
func (c *Connection) emitSentMessage(target, message string, msgType core.MessageType) {
	convID := strings.ToLower(target)
	from := c.Nick()

	// Ensure the conversation exists on the sender's side so the message can be
	// persisted. For outgoing PMs the conversation may not exist yet (first message
	// to a nick), mirroring what EnsureConversation does for incoming messages.
	c.getOrCreateConv(convID, false)

	c.emitEvent(&core.MessageEvent{
		ConversationID: convID,
		From:           from,
		Message:        message,
		Type:           msgType,
	})

	c.persistMessage(convID, from, message, msgType, false, time.Now().Unix(), "", "", "")
}

// persistMessage saves a message to the backend storage.
func (c *Connection) persistMessage(convID, from, message string, msgType core.MessageType, highlight bool, ts int64, msgID, account, replyTo string) {
	conv := c.GetConversation(convID)
	if conv == nil {
		slog.Warn("Conversation not found for message", "conversation_id", convID)
		return
	}

	msg := core.Message{
		From:      from,
		Message:   message,
		Type:      msgType,
		Highlight: highlight,
		Timestamp: ts,
		MsgID:     msgID,
		Account:   account,
		ReplyTo:   replyTo,
	}

	err := c.User().Core.Backend.SaveMessage(conv, msg)
	if err != nil {
		slog.Error("Failed to save message", "conversation_id", convID, "error", err)
	}
}

// emitEvent emits an event to the user's event subscribers.
func (c *Connection) emitEvent(event core.Event) {
	if event.GetConnectionID() == "" {
		event.SetConnectionID(c.ID())
	}
	c.User().EmitEvent(event)
}

// emitState emits a connection state change event.
func (c *Connection) emitState(state core.ConnectionState, message string) {
	c.emitEvent(&core.StateConnectionEvent{
		State:   state,
		Message: message,
	})
}

// emitInfo emits the connection info (nick, server details).
func (c *Connection) emitInfo() {
	c.mu.RLock()
	nick := c.nick
	c.mu.RUnlock()

	baseInfo := c.Info()
	info := map[string]any{fieldNick: nick}
	maps.Copy(info, baseInfo)
	c.emitEvent(&core.StateInfoEvent{
		Info: info,
	})
}

// isHighlight checks if a message should be highlighted for this user.
func (c *Connection) isHighlight(message string) bool {
	currentNick := c.Nick()
	if currentNick != "" && strings.Contains(strings.ToLower(message), strings.ToLower(currentNick)) {
		return true
	}

	keywords := c.User().HighlightKeywords()
	lowerMsg := strings.ToLower(message)
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lowerMsg, strings.ToLower(kw)) {
			return true
		}
	}

	return false
}

// getOrCreateConv returns the conversation for convID, creating it if needed.
// When isServiceAccount is true the look-up falls back to the server-log
// conversation (empty ID) instead of creating a new one.
func (c *Connection) getOrCreateConv(convID string, isServiceAccount bool) *core.Conversation {
	if conv := c.GetConversation(convID); conv != nil {
		return conv
	}
	if isServiceAccount {
		if conv := c.GetConversation(""); conv != nil {
			return conv
		}
		conv := core.NewConversationWithID("", c.Name(), c)
		c.AddConversation(conv)
		return conv
	}
	var conv *core.Conversation
	if convID == "" {
		conv = core.NewConversationWithID("", c.Name(), c)
	} else {
		conv = core.NewConversation(convID, c)
	}
	c.AddConversation(conv)
	return conv
}

// EnsureConversation finds or creates a conversation for a given target and sender.
// It handles private message redirection (target == self), wildcard target (server log),
// and service account redirection.
func (c *Connection) EnsureConversation(target, sender string) *core.Conversation {
	convID := target
	if target == "*" {
		convID = ""
	} else if target == c.Nick() {
		// Private message - use sender's nick as conversation ID
		convID = sender
	}

	// Service accounts (e.g. NickServ, ChanServ) are routed to an existing
	// conversation if one is open, otherwise they fall back to the server log.
	profile := c.Profile()
	isServiceAccount := profile != nil && profile.FindServiceAccount(sender, target) != ""
	return c.getOrCreateConv(convID, isServiceAccount)
}

// applyServiceAccountPrefix checks whether message starts with "sa: " for any
// configured service account name (case-insensitive). If it does, the prefix
// is stripped and target is replaced with the matching service account name.
func applyServiceAccountPrefix(serviceAccounts []string, target, message string) (string, string) {
	lower := strings.ToLower(message)
	for _, sa := range serviceAccounts {
		prefix := strings.ToLower(sa) + ":"
		if strings.HasPrefix(lower, prefix) && len(message) > len(prefix) {
			rest := message[len(prefix):]
			if rest[0] == ' ' || rest[0] == '\t' {
				return sa, strings.TrimLeft(rest, " \t")
			}
		}
	}
	return target, message
}

// Ensure Connection implements core.Connection interface.
var _ core.Connection = (*Connection)(nil)
