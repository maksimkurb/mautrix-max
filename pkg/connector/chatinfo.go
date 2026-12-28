package connector

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const (
	savedMessagesName = "Избранное"
	maxAvatarSize     = 10 << 20
)

// GetCapabilities implements [bridgev2.NetworkAPI].
func (c *Client) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	chatID, _ := parseChatID(portal.ID)
	return c.main.capabilities(c.canPost(c.cachedChat(chatID)))
}

func (c *Client) canPost(chat *maxgo.Chat) bool {
	return chat == nil || !chat.IsChannel() || chat.Owner == c.selfID || slices.Contains(chat.Admins, c.selfID)
}

func (c *Client) fetchChat(ctx context.Context, chatID int64) (*maxgo.Chat, error) {
	if chatID == 0 {
		return &maxgo.Chat{Type: maxgo.ChatTypeDialog}, nil
	}
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	chat, err := conn.GetChat(ctx, chatID)
	if err != nil {
		if chat = c.cachedChat(chatID); chat != nil {
			return chat, nil
		} else if chatID > 0 {
			// A dialog without messages doesn't exist on the server yet.
			return &maxgo.Chat{ID: chatID, Type: maxgo.ChatTypeDialog}, nil
		}
		return nil, err
	} else if chat.Gone {
		return nil, errors.New("you're not in this chat anymore")
	}
	c.cacheChat(chat)
	return chat, nil
}

// GetChatInfo implements [bridgev2.NetworkAPI].
func (c *Client) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	chatID, err := parseChatID(portal.ID)
	if err != nil {
		return nil, err
	}
	chat, err := c.fetchChat(ctx, chatID)
	if err != nil {
		return nil, err
	}
	return c.wrapChat(ctx, chatID, chat), nil
}

func (c *Client) wrapChat(ctx context.Context, chatID int64, chat *maxgo.Chat) *bridgev2.ChatInfo {
	members := &bridgev2.ChatMemberList{
		IsFull: true,
		MemberMap: bridgev2.ChatMemberMap{
			makeUserID(c.selfID): {EventSender: c.makeSender(chatID, c.selfID), Membership: event.MembershipJoin},
		},
		ExcludeChangesFromTimeline: true,
	}
	info := &bridgev2.ChatInfo{Members: members, CanBackfill: true, ExcludeChangesFromTimeline: true}
	if chatID >= 0 {
		info.Type = ptr.Ptr(database.RoomTypeDM)
		otherID := chatID ^ c.selfID
		if chatID == 0 {
			info.Name = ptr.Ptr(savedMessagesName)
		} else {
			members.MemberMap[makeUserID(otherID)] = c.wrapMember(chatID, otherID, c.getUsers(ctx, []int64{otherID})[otherID])
		}
		members.OtherUserID = makeUserID(otherID)
		return info
	}
	info.Type = ptr.Ptr(database.RoomTypeDefault)
	info.Name = &chat.Title
	info.Topic = &chat.Description
	info.Avatar = makeAvatar(chat.AvatarURL, 0)
	if chat.IsChannel() {
		sender := c.makeSender(chatID, 0)
		members.MemberMap[sender.Sender] = bridgev2.ChatMember{
			EventSender: sender,
			Membership:  event.MembershipJoin,
			UserInfo:    c.wrapChannel(chat),
			PowerLevel:  ptr.Ptr(50),
		}
		members.TotalMemberCount = chat.MemberCount
		members.PowerLevels = &bridgev2.PowerLevelOverrides{EventsDefault: ptr.Ptr(50)}
		if c.canPost(chat) {
			self := members.MemberMap[makeUserID(c.selfID)]
			self.PowerLevel = ptr.Ptr(50)
			members.MemberMap[makeUserID(c.selfID)] = self
		}
		return info
	}
	ids := slices.DeleteFunc(slices.Clone(chat.Members), func(id int64) bool { return id == c.selfID })
	if limit := max(c.main.Config.MaxGroupMembers, 0); len(ids) > limit {
		ids = ids[:limit]
	}
	// The bridge must not remove members that the server or the limit has left out.
	members.IsFull = chat.MemberCount > 0 && len(ids)+1 >= chat.MemberCount
	members.TotalMemberCount = max(chat.MemberCount, len(chat.Members))
	users := c.getUsers(ctx, ids)
	for _, id := range ids {
		members.MemberMap[makeUserID(id)] = c.wrapMember(chatID, id, users[id])
	}
	return info
}

func (c *Client) wrapMember(chatID, userID int64, user *maxgo.User) bridgev2.ChatMember {
	member := bridgev2.ChatMember{EventSender: c.makeSender(chatID, userID), Membership: event.MembershipJoin}
	if user != nil {
		member.UserInfo = c.wrapUser(user)
	}
	return member
}

func (c *Client) wrapUser(user *maxgo.User) *bridgev2.UserInfo {
	return &bridgev2.UserInfo{
		Name:   ptr.Ptr(c.main.Config.FormatDisplayname(user.Name, user.ID)),
		Avatar: makeAvatar(user.AvatarURL, user.AvatarID),
		IsBot:  &user.IsBot,
	}
}

func (c *Client) wrapChannel(chat *maxgo.Chat) *bridgev2.UserInfo {
	return &bridgev2.UserInfo{
		Name:   ptr.Ptr(c.main.Config.FormatDisplayname(chat.Title, max(chat.ID, -chat.ID))),
		Avatar: makeAvatar(chat.AvatarURL, 0),
	}
}

func makeAvatar(link string, id int64) *bridgev2.Avatar {
	if link == "" {
		return &bridgev2.Avatar{Remove: true}
	}
	avatarID := networkid.AvatarID(strconv.FormatInt(id, 10))
	if id == 0 {
		hash := sha256.Sum256([]byte(link))
		avatarID = networkid.AvatarID(hex.EncodeToString(hash[:16]))
	}
	return &bridgev2.Avatar{
		ID: avatarID,
		Get: func(ctx context.Context) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return maxgo.Download(ctx, link, maxAvatarSize)
		},
	}
}

// GetUserInfo implements [bridgev2.NetworkAPI].
func (c *Client) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	if channel, ok := strings.CutPrefix(string(ghost.ID), "c"); ok {
		id, err := strconv.ParseInt(channel, 10, 64)
		if err != nil {
			return nil, err
		}
		chat, err := c.fetchChat(ctx, -id)
		if err != nil {
			return nil, err
		}
		return c.wrapChannel(chat), nil
	}
	id, err := strconv.ParseInt(string(ghost.ID), 10, 64)
	if err != nil {
		return nil, err
	}
	user := c.getUsers(ctx, []int64{id})[id]
	if user == nil {
		return nil, fmt.Errorf("user %d not found", id)
	}
	return c.wrapUser(user), nil
}

var phoneRegex = regexp.MustCompile(`^\+\d{7,15}$`)

func normalizePhone(identifier string) (string, bool) {
	phone := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(identifier)
	return phone, phoneRegex.MatchString(phone)
}

// parseMaxLink returns a normalized link if the text is a link to MAX.
func parseMaxLink(text string) (string, bool) {
	if !strings.Contains(text, "://") {
		text = "https://" + text
	}
	link, err := url.Parse(text)
	if err != nil || (link.Host != "max.ru" && link.Host != "web.max.ru") || len(link.Path) < 2 {
		return "", false
	}
	return "https://max.ru" + link.EscapedPath(), true
}

// ResolveIdentifier implements [bridgev2.IdentifierResolvingNetworkAPI].
func (c *Client) ResolveIdentifier(ctx context.Context, identifier string, createChat bool) (*bridgev2.ResolveIdentifierResponse, error) {
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	var user *maxgo.User
	if phone, ok := normalizePhone(identifier); ok {
		user, err = conn.FindByPhone(ctx, phone)
	} else if id, parseErr := strconv.ParseInt(identifier, 10, 64); parseErr == nil && id > 0 {
		user = c.getUsers(ctx, []int64{id})[id]
	} else if link, ok := parseMaxLink(identifier); ok {
		_, user, err = conn.ResolveLink(ctx, link)
	} else {
		return nil, errors.New("specify a phone number starting with +, a numeric user ID or a max.ru link")
	}
	if err != nil {
		return nil, err
	} else if user == nil {
		return nil, nil
	}
	c.cacheUsers([]*maxgo.User{user})
	ghost, err := c.main.Bridge.GetGhostByID(ctx, makeUserID(user.ID))
	if err != nil {
		return nil, err
	}
	resp := &bridgev2.ResolveIdentifierResponse{Ghost: ghost, UserID: ghost.ID, UserInfo: c.wrapUser(user)}
	if createChat {
		resp.Chat = c.dialogWith(ctx, user.ID)
	}
	return resp, nil
}

// CreateChatWithGhost implements [bridgev2.GhostDMCreatingNetworkAPI].
func (c *Client) CreateChatWithGhost(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.CreateChatResponse, error) {
	id, err := strconv.ParseInt(string(ghost.ID), 10, 64)
	if err != nil {
		return nil, bridgev2.ErrCannotMessageUser
	}
	return c.dialogWith(ctx, id), nil
}

func (c *Client) dialogWith(ctx context.Context, userID int64) *bridgev2.CreateChatResponse {
	// MAX calculates dialog IDs from the IDs of the two users.
	chatID, key := c.chatKey(userID ^ c.selfID)
	return &bridgev2.CreateChatResponse{
		PortalKey:  key,
		PortalInfo: c.wrapChat(ctx, chatID, &maxgo.Chat{ID: chatID, Type: maxgo.ChatTypeDialog}),
	}
}

const historyPageSize = 100

// fetchHistory gets up to count messages before or after the given time, oldest first.
func fetchHistory(ctx context.Context, conn *maxgo.Client, chatID int64, from time.Time, forward bool, count int) (messages []*maxgo.Message, hasMore bool, err error) {
	seen := make(map[int64]bool)
	for len(messages) < count {
		size := min(count-len(messages), historyPageSize)
		next, prev := 0, size
		if forward {
			next, prev = size, 0
		}
		page, err := conn.GetHistory(ctx, chatID, from, next, prev)
		if err != nil {
			return nil, false, err
		}
		hasMore = false
		for _, msg := range page {
			if seen[msg.ID] {
				continue
			}
			seen[msg.ID] = true
			hasMore = true
			messages = append(messages, msg)
			if msg.Time.After(from) == forward {
				from = msg.Time
			}
		}
		// The server may return the message at the given time again, so a page isn't always full.
		if hasMore = hasMore && len(page) >= size-1; !hasMore {
			break
		}
	}
	slices.SortFunc(messages, func(a, b *maxgo.Message) int {
		return cmp.Or(a.Time.Compare(b.Time), cmp.Compare(a.ID, b.ID))
	})
	return messages, hasMore, nil
}

// FetchMessages implements [bridgev2.BackfillingNetworkAPI].
func (c *Client) FetchMessages(ctx context.Context, params bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	chatID, err := parseChatID(params.Portal.ID)
	if err != nil {
		return nil, err
	}
	from := time.Now()
	if params.AnchorMessage != nil {
		from = params.AnchorMessage.Timestamp
	}
	messages, hasMore, err := fetchHistory(ctx, conn, chatID, from, params.Forward && params.AnchorMessage != nil, max(params.Count, 1))
	if err != nil {
		return nil, err
	}
	resp := &bridgev2.FetchMessagesResponse{Forward: params.Forward, HasMore: hasMore}
	for _, msg := range messages {
		if msg.Removed || isControl(msg) {
			continue
		}
		sender := c.makeSender(chatID, msg.Sender)
		intent, ok := params.Portal.GetIntentFor(ctx, sender, c.login, bridgev2.RemoteEventBackfill)
		if !ok {
			continue
		}
		converted, err := c.convertMessage(ctx, params.Portal, intent, msg)
		if err != nil {
			return nil, err
		}
		item := &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           sender,
			ID:               makeMessageID(chatID, msg.ID),
			Timestamp:        msg.Time,
		}
		if msg.Reactions != nil {
			item.Reactions = c.wrapReactions(chatID, msg.Reactions).ToBackfill()
		}
		resp.Messages = append(resp.Messages, item)
	}
	return resp, nil
}
