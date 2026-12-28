package connector

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/format"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const (
	chatPageLimit   = 20
	chatsPerMessage = 50
)

var cmdListChats = &commands.FullHandler{
	Func: fnListChats,
	Name: "list-chats",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "List your MAX chats and their IDs",
		Args:        "[_part of the name_]",
	},
	RequiresLogin: true,
}

var cmdCreatePortal = &commands.FullHandler{
	Func: fnCreatePortal,
	Name: "create-portal",
	Help: commands.HelpMeta{
		Section:     commands.HelpSectionChats,
		Description: "Bridge one of your MAX chats",
		Args:        "<_chat ID or max.ru link_>",
	},
	RequiresLogin: true,
}

var cmdSyncChats = &commands.FullHandler{
	Func: fnSyncChats,
	Name: "sync-chats",
	Help: commands.HelpMeta{
		Section: commands.HelpSectionChats,
		Description: "Choose whether all your MAX chats are bridged, including new ones, " +
			"or only those you create with `create-portal` and `start-chat`",
		Args: "<all/selected>",
	},
	RequiresLogin: true,
}

// Bridge administrators can use these commands of the framework to act as another user or to link another user's
// chat to their own room. On this bridge an administrator must not be able to read other people's chats.
var (
	cmdNoSudo   = disabledCommand("sudo", commands.CommandSudo.Aliases)
	cmdNoBridge = disabledCommand("bridge", nil)
)

func disabledCommand(name string, aliases []string) *commands.FullHandler {
	return &commands.FullHandler{
		Func: func(ce *commands.Event) {
			ce.Reply("This command is disabled, because it gives access to other users' chats.")
		},
		Name:    name,
		Aliases: aliases,
		Help:    commands.HelpMeta{Section: commands.HelpSectionAdmin, Description: "Disabled"},
	}
}

// getClient returns the session of the user who has sent the command.
func getClient(ce *commands.Event) *Client {
	login := ce.User.GetDefaultLogin()
	if login == nil {
		ce.Reply("You're not logged in")
		return nil
	}
	client, ok := login.Client.(*Client)
	if !ok || !client.IsLoggedIn() {
		ce.Reply("You're not logged in")
		return nil
	}
	return client
}

// fetchChats returns the chats of the user that were active after the given time, newest first.
func (c *Client) fetchChats(ctx context.Context, since time.Time) ([]*maxgo.Chat, error) {
	conn, err := c.connection()
	if err != nil {
		return nil, err
	}
	before := time.Now()
	seen := make(map[int64]bool)
	var all []*maxgo.Chat
	for range chatPageLimit {
		chats, err := conn.ListChats(ctx, before)
		if err != nil {
			return nil, err
		}
		added := false
		for _, chat := range chats {
			if chat.LastEventTime.Before(before) && chat.LastEventTime.UnixMilli() > 0 {
				before = chat.LastEventTime
			}
			if !seen[chat.ID] {
				seen[chat.ID] = true
				added = true
				c.cacheChat(chat)
				if !chat.Gone {
					all = append(all, chat)
				}
			}
		}
		if !added || before.Before(since) {
			break
		}
	}
	slices.SortStableFunc(all, func(a, b *maxgo.Chat) int {
		return cmp.Compare(b.LastEventTime.UnixMilli(), a.LastEventTime.UnixMilli())
	})
	return all, nil
}

func fnListChats(ce *commands.Event) {
	client := getClient(ce)
	if client == nil {
		return
	}
	chats, err := client.fetchChats(ce.Ctx, time.Time{})
	if err != nil {
		ce.Log.Err(err).Msg("Failed to list chats")
		ce.Reply("Failed to get the list of chats: %v", err)
		return
	}
	var dialogs []int64
	for _, chat := range chats {
		if id, _ := client.chatKey(chat.ID); id > 0 {
			dialogs = append(dialogs, id^client.selfID)
		}
	}
	users := client.getUsers(ce.Ctx, dialogs)
	query := strings.ToLower(strings.Join(ce.Args, " "))
	var lines []string
	for _, chat := range chats {
		id, key := client.chatKey(chat.ID)
		icon, name := "👥", chat.Title
		switch {
		case id == 0:
			icon, name = "🔖", savedMessagesName
		case id > 0:
			icon = "👤"
			if user := users[id^client.selfID]; user != nil {
				name = user.Name
			}
		case chat.IsChannel():
			icon = "📢"
		}
		if !strings.Contains(strings.ToLower(name), query) {
			continue
		}
		line := fmt.Sprintf("* %s %s: `%d`", icon, format.EscapeMarkdown(name), id)
		portal, err := ce.Bridge.GetExistingPortalByKey(ce.Ctx, key)
		if err == nil && portal != nil && portal.MXID != "" {
			line += " ✅"
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		ce.Reply("No chats found")
		return
	}
	for chunk := range slices.Chunk(lines, chatsPerMessage) {
		ce.Reply("%s", strings.Join(chunk, "\n"))
	}
	ce.Reply("✅ marks the chats that are already bridged. Use `$cmdprefix create-portal <chat ID>` to bridge another one.")
}

func fnCreatePortal(ce *commands.Event) {
	if len(ce.Args) != 1 {
		ce.Reply("Usage: `$cmdprefix create-portal <chat ID or max.ru link>`")
		return
	}
	client := getClient(ce)
	if client == nil {
		return
	}
	chatID, err := strconv.ParseInt(ce.Args[0], 10, 64)
	if err != nil {
		link, ok := parseMaxLink(ce.Args[0])
		if !ok {
			ce.Reply("That's not a chat ID or a max.ru link. Use `$cmdprefix list-chats` to find the ID.")
			return
		}
		conn, err := client.connection()
		if err != nil {
			ce.Reply("%v", err)
			return
		}
		chat, user, err := conn.ResolveLink(ce.Ctx, link)
		switch {
		case err != nil:
			ce.Reply("Failed to open the link: %v", err)
			return
		case chat != nil:
			chatID = chat.ID
		case user != nil:
			chatID = user.ID ^ client.selfID
		default:
			ce.Reply("Nothing was found by that link")
			return
		}
	}
	chatID, key := client.chatKey(chatID)
	if chatID > 0 && client.getUsers(ce.Ctx, []int64{chatID ^ client.selfID})[chatID^client.selfID] == nil {
		ce.Reply("There's no such dialog. To write to a new person, use `$cmdprefix start-chat <phone number or user ID>`.")
		return
	}
	// This also checks that the user is in the chat.
	chat, err := client.fetchChat(ce.Ctx, chatID)
	if err != nil {
		ce.Reply("Failed to get the chat: %v", err)
		return
	}
	portal, err := ce.Bridge.GetPortalByKey(ce.Ctx, key)
	if err != nil {
		ce.Log.Err(err).Msg("Failed to get portal")
		ce.Reply("Failed to get the room of the chat")
		return
	}
	info := client.wrapChat(ce.Ctx, chatID, chat)
	existed := portal.MXID != ""
	if existed {
		// Another user has already bridged this group, so add this one to the room.
		portal.UpdateInfo(ce.Ctx, info, client.login, nil, time.Time{})
	} else if err = portal.CreateMatrixRoom(ce.Ctx, client.login, info); err != nil {
		ce.Log.Err(err).Msg("Failed to create portal")
		ce.Reply("Failed to create the room: %v", err)
		return
	}
	verb := "Created"
	if existed {
		verb = "The chat is already bridged:"
	}
	ce.Reply("%s [room](%s)", verb, portal.MXID.URI(ce.Bridge.Matrix.ServerName()).MatrixToURL())
}

func fnSyncChats(ce *commands.Event) {
	client := getClient(ce)
	if client == nil {
		return
	}
	var all bool
	switch {
	case len(ce.Args) == 1 && strings.EqualFold(ce.Args[0], "all"):
		all = true
	case len(ce.Args) == 1 && strings.EqualFold(ce.Args[0], "selected"):
	default:
		current := "selected"
		if client.syncsAllChats() {
			current = "all"
		}
		ce.Reply("Usage: `$cmdprefix sync-chats <all/selected>`. Current value: `%s`", current)
		return
	}
	client.lock.Lock()
	client.meta.SyncAllChats = &all
	client.lock.Unlock()
	if err := client.login.Save(ce.Ctx); err != nil {
		ce.Log.Err(err).Msg("Failed to save login")
		ce.Reply("Failed to save the setting")
		return
	}
	if !all {
		ce.Reply("New chats won't be bridged anymore. Existing rooms stay, use `$cmdprefix delete-portal` in a room to remove it.")
		return
	}
	chats, err := client.fetchChats(ce.Ctx, time.Time{})
	if err != nil {
		ce.Reply("The setting is saved, but getting the list of chats failed: %v", err)
		return
	}
	ce.Reply("Creating rooms for %d chats. New chats will be bridged automatically.", len(chats))
	for _, chat := range chats {
		client.queueResync(chat, true)
	}
}
