package connector

import (
	"context"
	"strconv"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const typingTimeout = 6 * time.Second

func formatID(id int64) string {
	return strconv.FormatInt(id, 10)
}

func (c *Client) handleEvent(ctx context.Context, pkt *maxgo.Packet) {
	switch pkt.Opcode {
	case maxgo.OpNotifMessage:
		if evt := maxgo.ParseMessageEvent(pkt); evt != nil {
			c.handleMessage(evt)
		}
	case maxgo.OpNotifDelete:
		evt := maxgo.ParseDeleteEvent(pkt)
		for _, id := range evt.MessageIDs {
			c.queueRemove(evt.ChatID, id, 0)
		}
	case maxgo.OpNotifTyping:
		evt := maxgo.ParseChatEvent(pkt)
		if evt.UserID == 0 || evt.UserID == c.selfID {
			return
		}
		c.login.QueueRemoteEvent(&simplevent.Typing{
			EventMeta: c.existingChatMeta(bridgev2.RemoteEventTyping, evt.ChatID, evt.UserID),
			Timeout:   typingTimeout,
		})
	case maxgo.OpNotifRead:
		evt := maxgo.ParseChatEvent(pkt)
		if evt.UserID == 0 || evt.Unread {
			return
		}
		c.login.QueueRemoteEvent(&simplevent.Receipt{
			EventMeta: c.existingChatMeta(bridgev2.RemoteEventReadReceipt, evt.ChatID, evt.UserID),
			ReadUpTo:  evt.ReadUpTo,
		})
	case maxgo.OpNotifReactions, maxgo.OpNotifYouReacted:
		c.handleReactions(ctx, maxgo.ParseChatEvent(pkt))
	case maxgo.OpNotifChat:
		if chat := maxgo.ParseChatUpdate(pkt); chat != nil {
			c.handleChatUpdate(chat)
		}
	case maxgo.OpNotifContact:
		if user := maxgo.ParseContactUpdate(pkt); user != nil {
			c.handleContactUpdate(ctx, user)
		}
	}
}

func (c *Client) existingChatMeta(evtType bridgev2.RemoteEventType, chatID, userID int64) simplevent.EventMeta {
	chatID, key := c.chatKey(chatID)
	return simplevent.EventMeta{
		Type:         evtType,
		PortalKey:    key,
		Sender:       c.makeSender(chatID, userID),
		OnlyExisting: true,
		LogContext: func(z zerolog.Context) zerolog.Context {
			return z.Int64("max_chat_id", chatID)
		},
	}
}

func (c *Client) handleMessage(evt *maxgo.MessageEvent) {
	chatID, _ := c.chatKey(evt.ChatID)
	if evt.Chat != nil {
		c.cacheChat(evt.Chat)
	}
	msg := evt.Message
	if msg.Removed {
		c.queueRemove(chatID, msg.ID, msg.Sender)
		return
	}
	if isControl(msg) {
		// Somebody joined, left, or changed the chat. Sync the chat instead of showing a message.
		c.queueRefresh(chatID, c.syncsAllChats())
		return
	}
	create := c.syncsAllChats()
	meta := c.existingChatMeta(bridgev2.RemoteEventMessage, chatID, msg.Sender)
	meta.OnlyExisting = !create
	meta.CreatePortal = create
	meta.Timestamp = msg.Time
	remote := &simplevent.Message[*maxgo.Message]{
		EventMeta:          meta,
		Data:               msg,
		ID:                 makeMessageID(chatID, msg.ID),
		ConvertMessageFunc: c.convertMessage,
		ConvertEditFunc:    c.convertEdit,
	}
	if msg.Edited {
		remote.Type = bridgev2.RemoteEventEdit
		remote.TargetMessage = remote.ID
		remote.CreatePortal = false
		remote.OnlyExisting = true
		if msg.UpdateTime != 0 {
			remote.Timestamp = time.UnixMilli(msg.UpdateTime)
		}
	}
	c.login.QueueRemoteEvent(remote)
}

func (c *Client) queueRemove(chatID, messageID, sender int64) {
	chatID, _ = c.chatKey(chatID)
	meta := c.existingChatMeta(bridgev2.RemoteEventMessageRemove, chatID, sender)
	if sender == 0 {
		// It's not known who has removed the message. The framework uses the sender of the message in this case.
		meta.Sender = bridgev2.EventSender{}
	}
	c.login.QueueRemoteEvent(&simplevent.MessageRemove{
		EventMeta:     meta,
		TargetMessage: makeMessageID(chatID, messageID),
	})
}

// queueResync updates the room of a chat and fetches missed messages.
func (c *Client) queueResync(chat *maxgo.Chat, create bool) {
	chatID, key := c.chatKey(chat.ID)
	if chat.Gone {
		return
	}
	evt := &simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: create,
			OnlyExisting: !create,
			LogContext: func(z zerolog.Context) zerolog.Context {
				return z.Int64("max_chat_id", chatID)
			},
		},
		GetChatInfoFunc: func(ctx context.Context, _ *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			return c.wrapChat(ctx, chatID, chat), nil
		},
	}
	if chat.LastMessage != nil {
		evt.LatestMessageTS = chat.LastMessage.Time
	}
	c.login.QueueRemoteEvent(evt)
}

// queueRefresh fetches the current state of a chat and updates its room.
func (c *Client) queueRefresh(chatID int64, create bool) {
	_, key := c.chatKey(chatID)
	c.login.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    key,
			CreatePortal: create,
			OnlyExisting: !create,
		},
		GetChatInfoFunc: func(ctx context.Context, _ *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			chat, err := c.fetchChat(ctx, chatID)
			if err != nil {
				return nil, err
			}
			return c.wrapChat(ctx, chatID, chat), nil
		},
	})
}

func (c *Client) handleChatUpdate(chat *maxgo.Chat) {
	c.cacheChat(chat)
	chatID, _ := c.chatKey(chat.ID)
	if chat.Gone {
		// The room stays: another person must not be able to delete the user's history by removing them from a group.
		return
	}
	c.queueRefresh(chatID, false)
}

func (c *Client) handleContactUpdate(ctx context.Context, user *maxgo.User) {
	c.cacheUsers([]*maxgo.User{user})
	ghost, err := c.main.Bridge.GetExistingGhostByID(ctx, makeUserID(user.ID))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get ghost for contact update")
	} else if ghost != nil {
		ghost.UpdateInfo(ctx, c.wrapUser(user))
	}
}

// handleReactions syncs all reactions of a message, because the events don't say who has reacted.
func (c *Client) handleReactions(ctx context.Context, evt *maxgo.ChatEvent) {
	chatID, key := c.chatKey(evt.ChatID)
	portal, err := c.main.Bridge.GetExistingPortalByKey(ctx, key)
	if err != nil || portal == nil || portal.MXID == "" || evt.MessageID == 0 {
		return
	}
	conn, err := c.connection()
	if err != nil {
		return
	}
	reactions, err := conn.GetReactions(ctx, chatID, evt.MessageID)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int64("max_chat_id", chatID).Msg("Failed to fetch reactions")
		return
	}
	meta := c.existingChatMeta(bridgev2.RemoteEventReactionSync, chatID, c.selfID)
	c.login.QueueRemoteEvent(&simplevent.ReactionSync{
		EventMeta:     meta,
		TargetMessage: makeMessageID(chatID, evt.MessageID),
		Reactions:     c.wrapReactions(chatID, reactions),
	})
}

// wrapReactions finds out who has reacted. It's only possible for the user and the other person in a dialog,
// so reactions of other group members aren't bridged.
func (c *Client) wrapReactions(chatID int64, reactions *maxgo.Reactions) *bridgev2.ReactionSyncData {
	makeUser := func(userID int64, emoji string) *bridgev2.ReactionSyncUser {
		user := &bridgev2.ReactionSyncUser{HasAllReactions: true}
		if emoji != "" {
			user.Reactions = []*bridgev2.BackfillReaction{{Sender: c.makeSender(chatID, userID), Emoji: emoji}}
		}
		return user
	}
	data := &bridgev2.ReactionSyncData{Users: map[networkid.UserID]*bridgev2.ReactionSyncUser{
		makeUserID(c.selfID): makeUser(c.selfID, reactions.Own),
	}}
	if chatID > 0 {
		var other string
		for emoji, count := range reactions.Counts {
			if emoji == reactions.Own {
				count--
			}
			if count > 0 {
				other = emoji
			}
		}
		otherID := chatID ^ c.selfID
		data.Users[makeUserID(otherID)] = makeUser(otherID, other)
	}
	return data
}

func (c *Client) convertEdit(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, msg *maxgo.Message) (*bridgev2.ConvertedEdit, error) {
	if meta, ok := existing[0].Metadata.(*MessageMetadata); ok && msg.UpdateTime != 0 && msg.UpdateTime <= meta.UpdateTime {
		// This edit was made through the bridge.
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	converted, err := c.convertMessage(ctx, portal, intent, msg)
	if err != nil {
		return nil, err
	}
	edit := &bridgev2.ConvertedEdit{}
	for _, part := range converted.Parts {
		for _, old := range existing {
			if old.PartID == part.ID {
				edit.ModifiedParts = append(edit.ModifiedParts, part.ToEditPart(old))
			}
		}
	}
	if len(edit.ModifiedParts) == 0 {
		return nil, bridgev2.ErrIgnoringRemoteEvent
	}
	return edit, nil
}
