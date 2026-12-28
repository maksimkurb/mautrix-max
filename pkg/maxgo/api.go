package maxgo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errUnexpected = errors.New("unexpected response from MAX")

// QRLogin is a pending login that must be approved in the MAX app.
type QRLogin struct {
	TrackID  string
	Link     string
	Expires  time.Time
	Interval time.Duration
}

// RequestQR starts a login by QR code.
func (c *Client) RequestQR(ctx context.Context) (*QRLogin, error) {
	resp, err := c.request(ctx, opQRRequest, map[string]any{})
	if err != nil {
		return nil, err
	}
	qr := &QRLogin{
		TrackID: toStr(resp["trackId"]),
		Link:    toStr(resp["qrLink"]),
		// The lifetime is used instead of the expiry timestamp so that the local clock doesn't matter.
		Expires:  time.Now().Add(time.Duration(toInt(resp["ttl"])) * time.Millisecond),
		Interval: max(time.Duration(toInt(resp["pollingInterval"]))*time.Millisecond, time.Second),
	}
	if qr.TrackID == "" || qr.Link == "" {
		return nil, errUnexpected
	}
	return qr, nil
}

// CheckQR reports whether the login was approved.
func (c *Client) CheckQR(ctx context.Context, qr *QRLogin) (bool, error) {
	resp, err := c.request(ctx, opQRStatus, map[string]any{"trackId": qr.TrackID})
	if err != nil {
		return false, err
	}
	approved, _ := toMap(resp["status"])["loginAvailable"].(bool)
	return approved, nil
}

// AuthResult has either a token or a password challenge.
type AuthResult struct {
	Token        string
	PasswordID   string
	PasswordHint string
}

func parseAuth(resp map[string]any) (*AuthResult, error) {
	challenge := toMap(resp["passwordChallenge"])
	res := &AuthResult{
		Token:        toStr(toMap(toMap(resp["tokenAttrs"])["LOGIN"])["token"]),
		PasswordID:   toStr(challenge["trackId"]),
		PasswordHint: toStr(challenge["hint"]),
	}
	if res.Token == "" && res.PasswordID == "" {
		return nil, errUnexpected
	}
	return res, nil
}

// FinishQR gets the result of an approved login.
func (c *Client) FinishQR(ctx context.Context, qr *QRLogin) (*AuthResult, error) {
	resp, err := c.request(ctx, opQRLogin, map[string]any{"trackId": qr.TrackID})
	if err != nil {
		return nil, err
	}
	return parseAuth(resp)
}

// CheckPassword answers a password challenge.
func (c *Client) CheckPassword(ctx context.Context, trackID, password string) (*AuthResult, error) {
	resp, err := c.request(ctx, opCheckPassword, map[string]any{"trackId": trackID, "password": password})
	if err != nil {
		return nil, err
	} else if code := toStr(resp["error"]); code != "" {
		return nil, &ServerError{Code: code}
	}
	return parseAuth(resp)
}

// LoginChatCount is the maximum number of chats in the response to a login.
const LoginChatCount = 40

// LoginData is the initial state of the account.
type LoginData struct {
	Self     *User
	Contacts []*User
	Chats    []*Chat
}

// Login authenticates the connection. Pushes start arriving after it.
func (c *Client) Login(ctx context.Context, token string) (*LoginData, error) {
	resp, err := c.request(ctx, opLogin, map[string]any{
		"token":        token,
		"interactive":  true,
		"chatsCount":   LoginChatCount,
		"chatsSync":    0,
		"contactsSync": 0,
		"presenceSync": 0,
		"draftsSync":   0,
	})
	if err != nil {
		return nil, err
	}
	profile := toMap(resp["profile"])
	if contact := toMap(profile["contact"]); contact != nil {
		profile = contact
	}
	data := &LoginData{
		Self:     parseUser(profile),
		Contacts: parseUsers(toList(resp["contacts"])),
		Chats:    parseChats(toList(resp["chats"])),
	}
	if data.Self == nil {
		return nil, errUnexpected
	}
	return data, nil
}

// Logout invalidates the token.
func (c *Client) Logout(ctx context.Context) error {
	_, err := c.request(ctx, opLogout, map[string]any{})
	return err
}

// GetUsers fetches profiles.
func (c *Client) GetUsers(ctx context.Context, ids []int64) ([]*User, error) {
	resp, err := c.request(ctx, opContactInfo, map[string]any{"contactIds": ids, "count": len(ids)})
	if err != nil {
		return nil, err
	}
	return parseUsers(toList(resp["contacts"])), nil
}

// FindByPhone finds a user by their phone number.
func (c *Client) FindByPhone(ctx context.Context, phone string) (*User, error) {
	resp, err := c.request(ctx, opFindByPhone, map[string]any{"phone": "+" + strings.TrimPrefix(phone, "+")})
	if err != nil {
		return nil, err
	}
	return parseUser(toMap(resp["contact"])), nil
}

// ResolveLink finds what a max.ru link points to. Both results may be nil.
func (c *Client) ResolveLink(ctx context.Context, link string) (*Chat, *User, error) {
	resp, err := c.request(ctx, opLinkInfo, map[string]any{"link": link})
	if err != nil {
		return nil, nil, err
	}
	user := toMap(resp["user"])
	if user == nil {
		user = toMap(resp["contact"])
	}
	return parseChat(toMap(resp["chat"])), parseUser(user), nil
}

// GetChat fetches a chat the user is in.
func (c *Client) GetChat(ctx context.Context, chatID int64) (*Chat, error) {
	resp, err := c.request(ctx, opChatInfo, map[string]any{"chatIds": []*MaxExtValue{NewMaxID(chatID)}})
	if err != nil {
		return nil, err
	}
	for _, chat := range parseChats(toList(resp["chats"])) {
		if chat.ID == chatID {
			return chat, nil
		}
	}
	return nil, errors.New("chat not found")
}

// ListChats fetches a page of chats that were last active before the given time, newest first.
func (c *Client) ListChats(ctx context.Context, before time.Time) ([]*Chat, error) {
	resp, err := c.request(ctx, opChatList, map[string]any{"marker": NewMaxID(before.UnixMilli())})
	if err != nil {
		return nil, err
	}
	return parseChats(toList(resp["chats"])), nil
}

// GetHistory fetches messages around the given time.
func (c *Client) GetHistory(ctx context.Context, chatID int64, from time.Time, forward, backward int) ([]*Message, error) {
	resp, err := c.request(ctx, opHistory, map[string]any{
		"chatId":      NewMaxID(chatID),
		"from":        NewMaxID(from.UnixMilli()),
		"forward":     forward,
		"backward":    backward,
		"getMessages": true,
	})
	if err != nil {
		return nil, err
	}
	var messages []*Message
	for _, item := range toList(resp["messages"]) {
		if msg := parseMessage(toMap(item)); msg != nil && msg.ID != 0 {
			messages = append(messages, msg)
		}
	}
	return messages, nil
}

// OutgoingMessage is a message to send.
type OutgoingMessage struct {
	Text     string
	Elements []Element
	ReplyTo  int64
	Attach   map[string]any
}

func elementPayload(elements []Element) []any {
	res := make([]any, len(elements))
	for i, el := range elements {
		res[i] = el.payload()
	}
	return res
}

// Send sends a message and returns it as saved by the server.
func (c *Client) Send(ctx context.Context, chatID int64, msg *OutgoingMessage) (*Message, error) {
	content := map[string]any{
		"text":     msg.Text,
		"cid":      NewMaxID(c.nextCID()),
		"elements": elementPayload(msg.Elements),
		"attaches": []any{},
	}
	if msg.Attach != nil {
		content["attaches"] = []any{msg.Attach}
	}
	if msg.ReplyTo != 0 {
		content["link"] = map[string]any{"type": LinkReply, "messageId": NewMaxID(msg.ReplyTo)}
	}
	payload := map[string]any{"chatId": chatID, "message": content, "notify": true}
	resp, err := c.request(ctx, opSend, payload)
	// A file may still be processed by the server. The client message ID stays the same, so it's safe to retry.
	for attempt := 0; attempt < 5 && isNotReady(err); attempt++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		resp, err = c.request(ctx, opSend, payload)
	}
	if err != nil {
		return nil, err
	}
	sent := parseMessage(toMap(resp["message"]))
	if sent == nil || sent.ID == 0 {
		return nil, errUnexpected
	}
	return sent, nil
}

func isNotReady(err error) bool {
	var se *ServerError
	return errors.As(err, &se) && strings.HasSuffix(se.Code, "not.ready")
}

// Edit changes the text of a message. The result is nil if the server doesn't return the message.
func (c *Client) Edit(ctx context.Context, chatID, messageID int64, text string, elements []Element) (*Message, error) {
	resp, err := c.request(ctx, opEdit, map[string]any{
		"chatId":    chatID,
		"messageId": NewMaxID(messageID),
		"text":      text,
		"elements":  elementPayload(elements),
	})
	if err != nil {
		return nil, err
	}
	return parseMessage(toMap(resp["message"])), nil
}

// Delete removes a message for everyone.
func (c *Client) Delete(ctx context.Context, chatID, messageID int64) error {
	_, err := c.request(ctx, opDelete, map[string]any{
		"chatId":     NewMaxID(chatID),
		"messageIds": []*MaxExtValue{NewMaxID(messageID)},
		"forMe":      false,
	})
	return err
}

// MarkRead marks a chat as read up to the message.
func (c *Client) MarkRead(ctx context.Context, chatID, messageID int64, ts time.Time) error {
	_, err := c.request(ctx, opMarkRead, map[string]any{
		"type":      "READ_MESSAGE",
		"chatId":    NewMaxID(chatID),
		"messageId": NewMaxID(messageID),
		"mark":      NewMaxID(ts.UnixMilli()),
	})
	return err
}

// Typing shows that the user is typing.
func (c *Client) Typing(ctx context.Context, chatID int64) error {
	_, err := c.request(ctx, opTyping, map[string]any{"chatId": NewMaxID(chatID), "type": "TEXT"})
	return err
}

// React sets the user's reaction to a message, or removes it if emoji is empty.
func (c *Client) React(ctx context.Context, chatID, messageID int64, emoji string) error {
	payload := map[string]any{"chatId": NewMaxID(chatID), "messageId": NewMaxID(messageID)}
	if emoji == "" {
		_, err := c.request(ctx, opUnreact, payload)
		return err
	}
	payload["reaction"] = map[string]any{"reactionType": "EMOJI", "id": NormalizeEmoji(emoji)}
	_, err := c.request(ctx, opReact, payload)
	return err
}

// NormalizeEmoji adjusts variation selectors to the form that MAX accepts.
func NormalizeEmoji(emoji string) string {
	runes := []rune(emoji)
	switch {
	case emoji == "\u2764":
		return "\u2764\ufe0f"
	case len(runes) == 2 && runes[1] == '\ufe0f' && runes[0] >= 0x10000:
		return string(runes[0])
	default:
		return emoji
	}
}

// GetReactions fetches the reactions to a message.
func (c *Client) GetReactions(ctx context.Context, chatID, messageID int64) (*Reactions, error) {
	resp, err := c.request(ctx, opGetReactions, map[string]any{
		"chatId":     NewMaxID(chatID),
		"messageIds": []*MaxExtValue{NewMaxID(messageID)},
	})
	if err != nil {
		return nil, err
	}
	res := parseReactions(toMap(toMap(resp["messagesReactions"])[fmt.Sprint(messageID)]))
	if res == nil {
		res = &Reactions{}
	}
	return res, nil
}
