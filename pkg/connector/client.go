package connector

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const (
	errBadToken     status.BridgeStateErrorCode = "max-bad-token"
	errDisconnected status.BridgeStateErrorCode = "max-disconnected"

	minReconnectDelay = 5 * time.Second
	maxReconnectDelay = 5 * time.Minute
	stableConnection  = time.Minute
	lastSeenInterval  = 5 * time.Minute
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		errBadToken:     "You were logged out of MAX. Log in again to continue.",
		errDisconnected: "Disconnected from MAX, reconnecting",
	})
}

var errNotConnected = bridgev2.WrapErrorInStatus(errors.New("not connected to MAX")).
	WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true)

// Client is a MAX session of one user.
type Client struct {
	main   *Connector
	login  *bridgev2.UserLogin
	meta   *UserLoginMetadata
	selfID int64

	lock  sync.RWMutex
	conn  *maxgo.Client
	stop  context.CancelFunc
	done  chan struct{}
	chats map[int64]*maxgo.Chat
	users map[int64]*maxgo.User
}

var (
	_ bridgev2.NetworkAPI                    = (*Client)(nil)
	_ bridgev2.NetworkAPIWithUserID          = (*Client)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*Client)(nil)
	_ bridgev2.EditHandlingNetworkAPI        = (*Client)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*Client)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*Client)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*Client)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*Client)(nil)
	_ bridgev2.IdentifierResolvingNetworkAPI = (*Client)(nil)
	_ bridgev2.GhostDMCreatingNetworkAPI     = (*Client)(nil)
)

// Connect implements [bridgev2.NetworkAPI].
func (c *Client) Connect(ctx context.Context) {
	if !c.IsLoggedIn() {
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateBadCredentials, Error: errBadToken})
		return
	}
	c.lock.Lock()
	defer c.lock.Unlock()
	if c.stop != nil {
		return
	}
	// The connection must outlive the context of the call.
	loopCtx, cancel := context.WithCancel(zerolog.Ctx(ctx).WithContext(c.main.Bridge.BackgroundCtx))
	c.stop = cancel
	c.done = make(chan struct{})
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	go c.connectLoop(loopCtx, c.done)
}

// Disconnect implements [bridgev2.NetworkAPI].
func (c *Client) Disconnect() {
	c.lock.Lock()
	stop, done := c.stop, c.done
	c.stop = nil
	c.lock.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

// IsLoggedIn implements [bridgev2.NetworkAPI].
func (c *Client) IsLoggedIn() bool {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.meta.Token != ""
}

// LogoutRemote implements [bridgev2.NetworkAPI].
func (c *Client) LogoutRemote(ctx context.Context) {
	c.endSession(ctx)
}

// endSession disconnects and makes the token invalid.
func (c *Client) endSession(ctx context.Context) {
	conn, err := c.connection()
	if err == nil {
		err = conn.Logout(ctx)
	}
	c.Disconnect()
	c.lock.Lock()
	token, deviceID := c.meta.Token, c.meta.DeviceID
	c.meta.Token = ""
	c.lock.Unlock()
	if err == nil || token == "" {
		return
	}
	// There was no working connection, so make one only for logging out.
	conn, err = maxgo.Dial(ctx, maxgo.Options{DeviceID: deviceID, Log: c.login.Log})
	if err == nil {
		defer conn.Close()
		if _, err = conn.Login(ctx, token); err == nil {
			err = conn.Logout(ctx)
		}
	}
	if err != nil && !maxgo.IsBadToken(err) {
		c.login.Log.Err(err).Msg("Failed to end the session in MAX, it can be ended in the app")
	}
}

// IsThisUser implements [bridgev2.NetworkAPI].
func (c *Client) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return userID == makeUserID(c.selfID)
}

// GetUserID implements [bridgev2.NetworkAPIWithUserID].
func (c *Client) GetUserID() networkid.UserID {
	return makeUserID(c.selfID)
}

func (c *Client) connection() (*maxgo.Client, error) {
	c.lock.RLock()
	defer c.lock.RUnlock()
	if c.conn == nil {
		return nil, errNotConnected
	}
	return c.conn, nil
}

func (c *Client) setConnection(conn *maxgo.Client) {
	c.lock.Lock()
	defer c.lock.Unlock()
	c.conn = conn
}

func (c *Client) connectLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	log := zerolog.Ctx(ctx)
	delay := minReconnectDelay
	for {
		started := time.Now()
		err := c.runConnection(ctx)
		if ctx.Err() != nil {
			return
		} else if maxgo.IsBadToken(err) {
			log.Warn().Err(err).Msg("Login token was rejected")
			c.lock.Lock()
			c.meta.Token = ""
			c.stop = nil
			c.lock.Unlock()
			if err = c.login.Save(ctx); err != nil {
				log.Err(err).Msg("Failed to save login")
			}
			c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateBadCredentials, Error: errBadToken})
			return
		}
		if time.Since(started) > stableConnection {
			delay = minReconnectDelay
		}
		// The delay is random so that logins of different users don't reconnect at the same moment.
		wait := delay/2 + rand.N(delay)
		log.Warn().Err(err).Stringer("retry_in", wait).Msg("Disconnected from MAX")
		c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: errDisconnected})
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		delay = min(delay*2, maxReconnectDelay)
	}
}

// runConnection connects and waits until the connection is lost.
func (c *Client) runConnection(ctx context.Context) error {
	c.lock.RLock()
	token, deviceID := c.meta.Token, c.meta.DeviceID
	c.lock.RUnlock()
	// New messages must wait until the chats are queued for fetching the missed ones. Otherwise a new message
	// would become the last known one, and it would look like nothing was missed.
	synced := make(chan struct{})
	eventCtx, cancelEvents := context.WithCancel(ctx)
	defer cancelEvents()
	conn, err := maxgo.Dial(ctx, maxgo.Options{
		DeviceID: deviceID,
		OnEvent: func(pkt *maxgo.Packet) {
			select {
			case <-synced:
				c.handleEvent(eventCtx, pkt)
			case <-eventCtx.Done():
			}
		},
		Log: zerolog.Ctx(ctx).With().Str("component", "max connection").Logger(),
	})
	if err != nil {
		return err
	}
	defer conn.Close()
	c.setConnection(conn)
	defer c.setConnection(nil)
	data, err := conn.Login(ctx, token)
	if err != nil {
		return err
	} else if data.Self.ID != c.selfID {
		return errors.New("the token belongs to another account")
	}
	c.cacheUsers(append(data.Contacts, data.Self))
	for _, chat := range data.Chats {
		c.cacheChat(chat)
	}
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnected})
	chats := data.Chats
	if lastSeen := c.lastSeen(); !lastSeen.IsZero() && len(chats) >= maxgo.LoginChatCount {
		// The login response only has the most recent chats, others may have missed messages too.
		if more, err := c.fetchChats(ctx, lastSeen); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to get the full list of chats")
		} else {
			chats = more
		}
	}
	for _, chat := range chats {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.queueResync(chat, c.syncsAllChats())
	}
	close(synced)
	c.saveLastSeen(ctx)
	ticker := time.NewTicker(lastSeenInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// The context can't be used for saving anymore.
			c.saveLastSeen(context.WithoutCancel(ctx))
			return ctx.Err()
		case <-conn.Done():
			// The connection may have been dead for a while, so the time of the last save is used.
			return maxgo.ErrDisconnected
		case <-ticker.C:
			c.saveLastSeen(ctx)
		}
	}
}

func (c *Client) lastSeen() time.Time {
	c.lock.RLock()
	defer c.lock.RUnlock()
	if c.meta.LastSeen == 0 {
		return time.Time{}
	}
	return time.UnixMilli(c.meta.LastSeen)
}

func (c *Client) saveLastSeen(ctx context.Context) {
	c.lock.Lock()
	// Ping failures are noticed with a delay, so some time is left in reserve.
	c.meta.LastSeen = time.Now().Add(-2 * time.Minute).UnixMilli()
	c.lock.Unlock()
	if err := c.login.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save login")
	}
}

func (c *Client) syncAllChatsOverride() *bool {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.meta.SyncAllChats
}

func (c *Client) syncsAllChats() bool {
	if override := c.syncAllChatsOverride(); override != nil {
		return *override
	}
	return c.main.Config.SyncAllChats
}

// chatKey returns the ID of a chat in requests and the key of its room.
func (c *Client) chatKey(chatID int64) (int64, networkid.PortalKey) {
	if chatID == c.selfID {
		// Saved messages have the ID 0, but some events use the user ID instead.
		chatID = 0
	}
	key := networkid.PortalKey{ID: networkid.PortalID(formatID(chatID))}
	if chatID >= 0 || c.main.Bridge.Config.SplitPortals {
		key.Receiver = c.login.ID
	}
	return chatID, key
}

func (c *Client) makeSender(chatID, userID int64) bridgev2.EventSender {
	if userID == 0 {
		// Channel posts have no sender.
		return bridgev2.EventSender{Sender: makeChannelUserID(chatID)}
	}
	return bridgev2.EventSender{
		IsFromMe:    userID == c.selfID,
		SenderLogin: makeLoginID(userID),
		Sender:      makeUserID(userID),
	}
}

func (c *Client) cacheChat(chat *maxgo.Chat) {
	c.lock.Lock()
	defer c.lock.Unlock()
	chatID := chat.ID
	if chatID == c.selfID {
		chatID = 0
	}
	if chat.Gone {
		delete(c.chats, chatID)
	} else {
		c.chats[chatID] = chat
	}
}

func (c *Client) cachedChat(chatID int64) *maxgo.Chat {
	c.lock.RLock()
	defer c.lock.RUnlock()
	return c.chats[chatID]
}

func (c *Client) cacheUsers(users []*maxgo.User) {
	c.lock.Lock()
	defer c.lock.Unlock()
	for _, user := range users {
		if user != nil {
			c.users[user.ID] = user
		}
	}
}

// getUsers returns the profiles that could be found, from the cache if possible.
func (c *Client) getUsers(ctx context.Context, ids []int64) map[int64]*maxgo.User {
	res := make(map[int64]*maxgo.User, len(ids))
	var missing []int64
	c.lock.RLock()
	for _, id := range ids {
		if user := c.users[id]; user != nil {
			res[id] = user
		} else {
			missing = append(missing, id)
		}
	}
	c.lock.RUnlock()
	conn, err := c.connection()
	if err != nil {
		return res
	}
	for chunk := range slices.Chunk(missing, 50) {
		users, err := conn.GetUsers(ctx, chunk)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to fetch user profiles")
			break
		}
		c.cacheUsers(users)
		for _, user := range users {
			res[user.ID] = user
		}
	}
	return res
}
