package maxgo

import (
	"slices"
	"strings"
	"time"
)

// Request opcodes.
const (
	opPing          = 1
	opInit          = 6
	opLogin         = 19
	opLogout        = 20
	opContactInfo   = 32
	opFindByPhone   = 46
	opChatInfo      = 48
	opHistory       = 49
	opMarkRead      = 50
	opChatList      = 53
	opSend          = 64
	opTyping        = 65
	opDelete        = 66
	opEdit          = 67
	opPhotoUpload   = 80
	opVideoUpload   = 82
	opVideoURL      = 83
	opFileUpload    = 87
	opFileURL       = 88
	opLinkInfo      = 89
	opCheckPassword = 115
	opReact         = 178
	opUnreact       = 179
	opGetReactions  = 180
	opQRRequest     = 288
	opQRStatus      = 289
	opQRLogin       = 291
)

// Opcodes of server pushes.
const (
	OpNotifMessage    = 128
	OpNotifTyping     = 129
	OpNotifRead       = 130
	OpNotifContact    = 131
	OpNotifChat       = 135
	OpNotifAttach     = 136
	OpNotifDelete     = 142
	OpNotifReactions  = 155
	OpNotifYouReacted = 156
	statusRemoved     = "REMOVED"
	statusDeleted     = "DELETED"
	statusEdited      = "EDITED"
	statusClosed      = "CLOSED"
	statusLeft        = "LEFT"
	ChatTypeDialog    = "DIALOG"
	ChatTypeGroup     = "CHAT"
	ChatTypeChannel   = "CHANNEL"
	chatTypeBroadcast = "BROADCAST"
	LinkReply         = "REPLY"
	LinkForward       = "FORWARD"
	nameTypeProfile   = "ONEME"
)

// User is a MAX account.
type User struct {
	ID        int64
	Name      string
	AvatarURL string
	AvatarID  int64
	IsBot     bool
}

func parseUser(m map[string]any) *User {
	id := toInt(m["id"])
	if id == 0 {
		return nil
	}
	u := &User{
		ID:        id,
		AvatarURL: firstStr(m, "baseUrl", "baseRawUrl"),
		AvatarID:  toInt(m["photoId"]),
		IsBot:     slices.Contains(toList(m["options"]), any("BOT")),
	}
	for _, item := range toList(m["names"]) {
		// Names of other types come from the address book of the logged-in user. Contacts are shared
		// between all users of the bridge, so only the name the person has chosen themselves is used.
		if name := toMap(item); toStr(name["type"]) == nameTypeProfile || toStr(name["type"]) == "" {
			full := strings.TrimSpace(toStr(name["firstName"]) + " " + toStr(name["lastName"]))
			if full == "" {
				full = strings.TrimSpace(toStr(name["name"]))
			}
			if full != "" {
				u.Name = full
				break
			}
		}
	}
	return u
}

func parseUsers(list []any) []*User {
	users := make([]*User, 0, len(list))
	for _, item := range list {
		if u := parseUser(toMap(item)); u != nil {
			users = append(users, u)
		}
	}
	return users
}

// Chat is a dialog, group or channel.
type Chat struct {
	ID            int64
	Type          string
	Title         string
	Description   string
	AvatarURL     string
	Owner         int64
	Admins        []int64
	Members       []int64
	MemberCount   int
	LastEventTime time.Time
	LastMessage   *Message
	// Gone is set if the chat was closed or deleted, or the user isn't in it anymore.
	Gone bool
}

// IsChannel reports whether the chat is a channel, where posts have no personal sender.
func (chat *Chat) IsChannel() bool {
	return chat.Type == ChatTypeChannel
}

func parseChat(m map[string]any) *Chat {
	if _, ok := m["id"]; !ok {
		return nil
	}
	status := toStr(m["status"])
	chat := &Chat{
		ID:            toInt(m["id"]),
		Type:          toStr(m["type"]),
		Title:         toStr(m["title"]),
		Description:   toStr(m["description"]),
		AvatarURL:     firstStr(m, "baseIconUrl", "baseRawIconUrl"),
		Owner:         toInt(m["owner"]),
		MemberCount:   int(toInt(m["participantsCount"])),
		LastEventTime: time.UnixMilli(toInt(m["lastEventTime"])),
		LastMessage:   parseMessage(toMap(m["lastMessage"])),
		Gone:          status == statusClosed || status == statusDeleted || status == statusLeft,
	}
	switch {
	case chat.Type == chatTypeBroadcast:
		chat.Type = ChatTypeChannel
	case chat.Type == "" && chat.ID >= 0:
		chat.Type = ChatTypeDialog
	case chat.Type == "":
		chat.Type = ChatTypeGroup
	}
	for key := range toMap(m["participants"]) {
		if id := toInt(key); id != 0 {
			chat.Members = append(chat.Members, id)
		}
	}
	slices.Sort(chat.Members)
	for key := range toMap(m["adminParticipants"]) {
		if id := toInt(key); id != 0 {
			chat.Admins = append(chat.Admins, id)
		}
	}
	for _, item := range toList(m["admins"]) {
		if id := toInt(item); id != 0 && !slices.Contains(chat.Admins, id) {
			chat.Admins = append(chat.Admins, id)
		}
	}
	return chat
}

func parseChats(list []any) []*Chat {
	chats := make([]*Chat, 0, len(list))
	for _, item := range list {
		if chat := parseChat(toMap(item)); chat != nil {
			chats = append(chats, chat)
		}
	}
	return chats
}

// Element is a formatted range in a message. Offsets are in UTF-16 code units.
type Element struct {
	Type   string
	From   int
	Length int
	URL    string
}

func (e Element) payload() map[string]any {
	res := map[string]any{"type": e.Type, "from": e.From, "length": e.Length}
	if e.URL != "" {
		res["attributes"] = map[string]any{"url": e.URL}
	}
	return res
}

// Attachment is a file or another object in a message.
type Attachment struct {
	Type     string
	ID       int64
	Token    string
	URL      string
	Name     string
	Size     int64
	Width    int
	Height   int
	Duration int
	Lat, Lon float64
	Title    string
	Options  []string
	Links    []AttachmentLink
	// Event is the name of the change for CONTROL attachments and the outcome for CALL ones.
	Event string
}

// AttachmentLink is a button with a link.
type AttachmentLink struct {
	Text, URL string
}

func parseAttachment(m map[string]any) *Attachment {
	att := &Attachment{
		Type:     toStr(m["_type"]),
		Token:    toStr(m["token"]),
		URL:      firstStr(m, "baseUrl", "url"),
		Name:     toStr(m["name"]),
		Size:     toInt(m["size"]),
		Width:    int(toInt(m["width"])),
		Height:   int(toInt(m["height"])),
		Duration: int(toInt(m["duration"])),
		Lat:      toFloat(m["latitude"]),
		Lon:      toFloat(m["longitude"]),
		Title:    firstStr(m, "title", "question"),
		Event:    firstStr(m, "event", "hangupType"),
	}
	for _, key := range []string{"fileId", "videoId", "audioId", "photoId"} {
		if att.ID = toInt(m[key]); att.ID != 0 {
			break
		}
	}
	if att.Type == "CONTACT" && att.Name == "" {
		att.Name = strings.TrimSpace(toStr(m["firstName"]) + " " + toStr(m["lastName"]))
	}
	for _, item := range toList(m["answers"]) {
		att.Options = append(att.Options, toStr(toMap(item)["text"]))
	}
	for _, row := range toList(toMap(m["keyboard"])["buttons"]) {
		for _, item := range toList(row) {
			button := toMap(item)
			if url := toStr(button["url"]); url != "" {
				att.Links = append(att.Links, AttachmentLink{Text: toStr(button["text"]), URL: url})
			}
		}
	}
	return att
}

// Link points to the message this one replies to or forwards.
type Link struct {
	Type      string
	MessageID int64
	ChatName  string
	Message   *Message
}

// Reactions are the reaction counters of a message. MAX doesn't tell who has reacted.
type Reactions struct {
	Counts map[string]int
	Own    string
}

func parseReactions(m map[string]any) *Reactions {
	if m == nil {
		return nil
	}
	res := &Reactions{Own: toStr(m["yourReaction"]), Counts: make(map[string]int)}
	for _, item := range toList(m["counters"]) {
		counter := toMap(item)
		if emoji := toStr(counter["reaction"]); emoji != "" {
			res.Counts[emoji] = int(toInt(counter["count"]))
		}
	}
	return res
}

// Message is a message in a chat.
type Message struct {
	ID         int64
	Sender     int64
	Time       time.Time
	UpdateTime int64
	Text       string
	Elements   []Element
	Attaches   []*Attachment
	Link       *Link
	Reactions  *Reactions
	Edited     bool
	Removed    bool
}

func parseMessage(m map[string]any) *Message {
	return parseMessageDepth(m, 0)
}

func parseMessageDepth(m map[string]any, depth int) *Message {
	if m == nil {
		return nil
	}
	status := toStr(m["status"])
	msg := &Message{
		ID:         toInt(m["id"]),
		Sender:     toInt(m["sender"]),
		Time:       time.UnixMilli(toInt(m["time"])),
		UpdateTime: toInt(m["updateTime"]),
		Text:       toStr(m["text"]),
		Reactions:  parseReactions(toMap(m["reactionInfo"])),
		Edited:     status == statusEdited,
		Removed:    status == statusRemoved || status == statusDeleted,
	}
	for _, item := range toList(m["elements"]) {
		el := toMap(item)
		msg.Elements = append(msg.Elements, Element{
			Type:   toStr(el["type"]),
			From:   int(toInt(el["from"])),
			Length: int(toInt(el["length"])),
			URL:    toStr(toMap(el["attributes"])["url"]),
		})
	}
	for _, item := range toList(m["attaches"]) {
		if att := toMap(item); att != nil {
			msg.Attaches = append(msg.Attaches, parseAttachment(att))
		}
	}
	if link := toMap(m["link"]); link != nil && depth == 0 {
		msg.Link = &Link{
			Type:      toStr(link["type"]),
			MessageID: toInt(link["messageId"]),
			ChatName:  toStr(link["chatName"]),
			Message:   parseMessageDepth(toMap(link["message"]), depth+1),
		}
		if msg.Link.MessageID == 0 && msg.Link.Message != nil {
			msg.Link.MessageID = msg.Link.Message.ID
		}
	}
	return msg
}

// MessageEvent is the content of OpNotifMessage.
type MessageEvent struct {
	ChatID  int64
	Chat    *Chat
	Message *Message
}

// ParseMessageEvent parses a new, edited or removed message.
func ParseMessageEvent(pkt *Packet) *MessageEvent {
	m := toMap(pkt.Payload)
	evt := &MessageEvent{
		ChatID:  toInt(m["chatId"]),
		Chat:    parseChat(toMap(m["chat"])),
		Message: parseMessage(toMap(m["message"])),
	}
	if _, ok := m["chatId"]; !ok && evt.Chat != nil {
		evt.ChatID = evt.Chat.ID
	}
	if evt.Message == nil || evt.Message.ID == 0 {
		return nil
	}
	return evt
}

// DeleteEvent is the content of OpNotifDelete.
type DeleteEvent struct {
	ChatID     int64
	MessageIDs []int64
}

// ParseDeleteEvent parses a removal of messages.
func ParseDeleteEvent(pkt *Packet) *DeleteEvent {
	m := toMap(pkt.Payload)
	evt := &DeleteEvent{ChatID: toInt(m["chatId"])}
	if chat := parseChat(toMap(m["chat"])); chat != nil {
		evt.ChatID = chat.ID
	}
	for _, item := range toList(m["messageIds"]) {
		evt.MessageIDs = append(evt.MessageIDs, toInt(item))
	}
	return evt
}

// ChatEvent is the content of typing, read and reaction pushes. Fields that don't apply are empty.
type ChatEvent struct {
	ChatID    int64
	UserID    int64
	MessageID int64
	ReadUpTo  time.Time
	Unread    bool
}

// ParseChatEvent parses a typing, read or reaction push.
func ParseChatEvent(pkt *Packet) *ChatEvent {
	m := toMap(pkt.Payload)
	unread, _ := m["setAsUnread"].(bool)
	return &ChatEvent{
		ChatID:    toInt(m["chatId"]),
		UserID:    toInt(m["userId"]),
		MessageID: toInt(m["messageId"]),
		ReadUpTo:  time.UnixMilli(toInt(m["mark"])),
		Unread:    unread,
	}
}

// ParseChatUpdate parses OpNotifChat. It returns nil if there's no chat in the packet.
func ParseChatUpdate(pkt *Packet) *Chat {
	return parseChat(toMap(toMap(pkt.Payload)["chat"]))
}

// ParseContactUpdate parses OpNotifContact. It returns nil if there's no user in the packet.
func ParseContactUpdate(pkt *Packet) *User {
	return parseUser(toMap(toMap(pkt.Payload)["contact"]))
}
