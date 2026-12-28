package connector

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

// isControl reports whether the message only describes a change of the chat.
func isControl(msg *maxgo.Message) bool {
	return msg.Text == "" && len(msg.Attaches) > 0 && msg.Attaches[0].Type == "CONTROL"
}

func (c *Client) convertMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, msg *maxgo.Message) (*bridgev2.ConvertedMessage, error) {
	chatID, err := parseChatID(portal.ID)
	if err != nil {
		return nil, err
	}
	res := &bridgev2.ConvertedMessage{}
	source, header := msg, ""
	if link := msg.Link; link != nil {
		switch {
		case link.Type == maxgo.LinkReply && link.MessageID != 0:
			res.ReplyTo = &networkid.MessageOptionalPartID{MessageID: makeMessageID(chatID, link.MessageID)}
		case link.Type == maxgo.LinkForward && link.Message != nil:
			source = link.Message
			header = "Переслано от " + c.forwardSource(ctx, link)
		}
	}

	attachments := source.Attaches
	for i, att := range attachments {
		part := c.convertAttachment(ctx, portal, intent, chatID, msg.ID, att)
		if part == nil {
			continue
		}
		part.ID = networkid.PartID("a" + strconv.Itoa(i))
		res.Parts = append(res.Parts, part)
	}
	if text := makeText(source, header); text != nil {
		res.Parts = append(res.Parts, text)
	}
	if len(res.Parts) == 0 {
		res.Parts = append(res.Parts, notice("Сообщение нельзя показать здесь, откройте его в приложении MAX"))
	}
	if !res.MergeCaption() && len(res.Parts) == 1 {
		res.Parts[0].ID = ""
	}
	meta := &MessageMetadata{UpdateTime: msg.UpdateTime}
	for _, part := range res.Parts {
		part.DBMetadata = meta
	}
	return res, nil
}

func (c *Client) forwardSource(ctx context.Context, link *maxgo.Link) string {
	if link.ChatName != "" {
		return link.ChatName
	} else if user := c.getUsers(ctx, []int64{link.Message.Sender})[link.Message.Sender]; user != nil && user.Name != "" {
		return user.Name
	}
	return "неизвестного отправителя"
}

func makeText(msg *maxgo.Message, header string) *bridgev2.ConvertedMessagePart {
	body, formatted := msg.Text, toHTML(msg.Text, msg.Elements)
	plain := func(text string) string { return strings.ReplaceAll(html.EscapeString(text), "\n", "<br>") }
	for _, att := range msg.Attaches {
		for _, button := range att.Links {
			link := safeLink(button.URL)
			if link == "" {
				continue
			}
			if formatted == "" {
				formatted = plain(body)
			}
			body += fmt.Sprintf("\n%s: %s", button.Text, link)
			formatted += fmt.Sprintf(`<br><a href="%s">%s</a>`, html.EscapeString(link), html.EscapeString(button.Text))
		}
	}
	if header != "" {
		if formatted == "" {
			formatted = plain(body)
		}
		body = header + "\n" + body
		formatted = "<em>" + html.EscapeString(header) + "</em><br>" + formatted
	}
	if body == "" {
		return nil
	}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: body, Mentions: &event.Mentions{}}
	if formatted != "" {
		content.Format, content.FormattedBody = event.FormatHTML, formatted
	}
	return &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
}

func notice(text string) *bridgev2.ConvertedMessagePart {
	return &bridgev2.ConvertedMessagePart{
		Type:    event.EventMessage,
		Content: &event.MessageEventContent{MsgType: event.MsgNotice, Body: text, Mentions: &event.Mentions{}},
	}
}

func (c *Client) convertAttachment(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, chatID, msgID int64, att *maxgo.Attachment) *bridgev2.ConvertedMessagePart {
	switch att.Type {
	case "INLINE_KEYBOARD", "CONTROL", "SHARE":
		// Buttons are added to the text. Shared links are already in the text.
		return nil
	case "PHOTO", "STICKER", "VIDEO", "AUDIO", "FILE":
		part, err := c.convertMedia(ctx, portal, intent, chatID, msgID, att)
		if err == nil {
			return part
		}
		zerolog.Ctx(ctx).Err(err).Str("attachment_type", att.Type).Msg("Failed to bridge attachment")
		if errors.Is(err, maxgo.ErrTooLarge) {
			return notice("Файл слишком большой, откройте его в приложении MAX")
		}
		return notice("Не удалось получить файл, откройте его в приложении MAX")
	case "LOCATION":
		geo := fmt.Sprintf("%.6f,%.6f", att.Lat, att.Lon)
		return &bridgev2.ConvertedMessagePart{
			Type: event.EventMessage,
			Content: &event.MessageEventContent{
				MsgType: event.MsgLocation, Body: "Геолокация: " + geo, GeoURI: "geo:" + geo, Mentions: &event.Mentions{},
			},
		}
	case "CONTACT":
		return notice("👤 Контакт: " + att.Name)
	case "POLL":
		return notice("📊 Опрос: " + att.Title + "\n• " + strings.Join(att.Options, "\n• ") +
			"\nПроголосовать можно в приложении MAX")
	case "CALL":
		if att.Duration == 0 || att.Event == "MISSED" || att.Event == "CANCELED" || att.Event == "REJECTED" {
			return notice("📞 Пропущенный звонок")
		}
		return notice("📞 Звонок")
	default:
		return notice("Это вложение можно открыть только в приложении MAX")
	}
}

func (c *Client) convertMedia(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, chatID, msgID int64, att *maxgo.Attachment) (*bridgev2.ConvertedMessagePart, error) {
	maxSize := c.main.maxFileSize.Load()
	if att.Size > maxSize {
		return nil, maxgo.ErrTooLarge
	}
	link := att.URL
	if att.Type == "VIDEO" || att.Type == "FILE" {
		conn, err := c.connection()
		if err != nil {
			return nil, err
		}
		if att.Type == "VIDEO" {
			link, err = conn.VideoURL(ctx, chatID, msgID, att.ID, att.Token)
		} else {
			link, err = conn.FileURL(ctx, chatID, msgID, att.ID)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := c.main.mediaSlots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer c.main.mediaSlots.Release(1)
	downloadCtx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	data, err := maxgo.Download(downloadCtx, link, maxSize)
	if err != nil {
		return nil, err
	}
	mimeType, _, _ := strings.Cut(http.DetectContentType(data), ";")
	content := &event.MessageEventContent{
		Info: &event.FileInfo{
			MimeType: mimeType, Size: len(data), Width: att.Width, Height: att.Height,
		},
		Mentions: &event.Mentions{},
	}
	part := &bridgev2.ConvertedMessagePart{Type: event.EventMessage, Content: content}
	switch att.Type {
	case "PHOTO":
		content.MsgType, content.Body = event.MsgImage, "image"+extension(mimeType)
	case "STICKER":
		part.Type, content.Body = event.EventSticker, "sticker"+extension(mimeType)
	case "VIDEO":
		content.MsgType, content.Body = event.MsgVideo, "video.mp4"
		content.Info.Duration = att.Duration
	case "AUDIO":
		content.MsgType, content.Body = event.MsgAudio, "voice"+extension(mimeType)
		if mimeType == "application/ogg" {
			content.Info.MimeType = "audio/ogg"
		}
		content.Info.Duration = att.Duration
		content.MSC3245Voice = &event.MSC3245Voice{}
		content.MSC1767Audio = &event.MSC1767Audio{Duration: att.Duration}
	case "FILE":
		content.MsgType, content.Body = event.MsgFile, cleanFileName(att.Name)
	}
	content.FileName = content.Body
	content.URL, content.File, err = intent.UploadMedia(ctx, portal.MXID, data, content.Body, content.Info.MimeType)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaReuploadFailed, err)
	}
	return part, nil
}

func extension(mimeType string) string {
	switch mimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "application/ogg", "audio/ogg":
		return ".ogg"
	case "audio/mpeg":
		return ".mp3"
	case "video/mp4", "audio/mp4":
		return ".m4a"
	default:
		return ""
	}
}

const maxFileNameLength = 120

// cleanFileName makes sure that a name from another person can't contain a path or invisible characters.
func cleanFileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, strings.ReplaceAll(name, `\`, "/"))
	if name = path.Base(name); name == "." || name == "/" || name == ".." {
		return "file"
	}
	if runes := []rune(name); len(runes) > maxFileNameLength {
		// Keep the end, because it has the extension.
		name = string(runes[len(runes)-maxFileNameLength:])
	}
	return name
}
