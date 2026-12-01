package discord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Attachment is a file the user sent with a message.
type Attachment struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
}

// Event is one Discord message, as far as atlas reads it.
type Event struct {
	ID        string
	ChannelID string
	GuildID   string
	AuthorID  string
	Bot       bool // sent by a bot (atlas itself included): never handled
	DM        bool
	// ParentID is the channel a thread message lives in; "" outside threads (and when unknown).
	ParentID    string
	Text        string
	Reference   string      // the message this one replies to ("" when none)
	Attachments []Attachment
}

// Conn is the slice of Discord the bot needs. Production is a discordgo gateway
// session (below); tests run a scriptable fake so no real token is required.
// Send takes one already-formatted message (the Bot splits and appends media itself).
type Conn interface {
	// Open starts receiving messages and calls handle for each, until Close.
	Open(ctx context.Context, handle func(Event)) error
	Close()
	Send(ctx context.Context, channelID, text, replyTo string) (msgID string, err error)
	SendFile(ctx context.Context, channelID, name string, data []byte, text string) error
	Typing(ctx context.Context, channelID string) error
	Thread(ctx context.Context, channelID, name string) (threadID string, err error)
	DeleteThread(ctx context.Context, threadID string) error
	DM(ctx context.Context, userID string) (channelID string, err error)
	// Download fetches a file the user sent (an attachment URL), reading at most limit bytes.
	Download(ctx context.Context, url string, limit int64) ([]byte, error)
}

// goConn is the discordgo implementation of Conn.
type goConn struct {
	s    *discordgo.Session
	http *http.Client
}

// newGoConn builds the session for a token (raw or already "Bot "-prefixed).
func newGoConn(token string) (*goConn, error) {
	if !strings.HasPrefix(token, "Bot ") {
		token = "Bot " + token
	}
	s, err := discordgo.New(token)
	if err != nil {
		return nil, err
	}
	// the message content intent is privileged: the bot must have it switched on in the developer portal
	s.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentsMessageContent
	s.Client = &http.Client{Timeout: 45 * time.Second}
	return &goConn{s: s, http: &http.Client{Timeout: 45 * time.Second}}, nil
}

// me reports the bot's username (and validates the token) before the gateway connects.
func (c *goConn) me() (string, error) {
	u, err := c.s.User("@me")
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

func (c *goConn) Open(ctx context.Context, handle func(Event)) error {
	c.s.AddHandler(func(s *discordgo.Session, m *discordgo.MessageCreate) {
		if m.Author == nil || m.Author.ID == "" || m.Author.Bot { // bots are never the owner
			return
		}
		parent := ""
		if m.GuildID != "" { // is this a thread of the bound channel? needs a channel lookup (cached after the first)
			if ch, err := s.Channel(m.ChannelID); err == nil && ch.IsThread() {
				parent = ch.ParentID
			}
		}
		ev := Event{ID: m.ID, ChannelID: m.ChannelID, GuildID: m.GuildID, AuthorID: m.Author.ID,
			DM: m.GuildID == "", ParentID: parent, Text: m.Content}
		if m.ReferencedMessage != nil {
			ev.Reference = m.ReferencedMessage.ID
		}
		for _, a := range m.Attachments {
			ev.Attachments = append(ev.Attachments, Attachment{ID: a.ID, URL: a.URL, Name: a.Filename, MIME: a.ContentType, Size: int64(a.Size)})
		}
		handle(ev)
	})
	return c.s.Open()
}

func (c *goConn) Close() { _ = c.s.Close() }

// quiet keeps a message from pinging anyone (@everyone in a reply included) and from link embeds.
func quiet(ms *discordgo.MessageSend) *discordgo.MessageSend {
	ms.AllowedMentions = &discordgo.MessageAllowedMentions{}
	ms.Flags = discordgo.MessageFlagsSuppressEmbeds
	return ms
}

func (c *goConn) Send(ctx context.Context, channelID, text, replyTo string) (string, error) {
	ms := quiet(&discordgo.MessageSend{Content: text})
	if replyTo != "" {
		ms.Reference = &discordgo.MessageReference{MessageID: replyTo, ChannelID: channelID}
	}
	m, err := c.s.ChannelMessageSendComplex(channelID, ms)
	if err != nil {
		return "", err
	}
	return m.ID, nil
}

func (c *goConn) SendFile(ctx context.Context, channelID, name string, data []byte, text string) error {
	ms := quiet(&discordgo.MessageSend{Content: text, Files: []*discordgo.File{{Name: name, Reader: bytes.NewReader(data)}}})
	_, err := c.s.ChannelMessageSendComplex(channelID, ms)
	return err
}

func (c *goConn) Typing(ctx context.Context, channelID string) error {
	return c.s.ChannelTyping(channelID)
}

func (c *goConn) Thread(ctx context.Context, channelID, name string) (string, error) {
	th, err := c.s.ThreadStartComplex(channelID, &discordgo.ThreadStart{
		Name: name, Type: discordgo.ChannelTypeGuildPublicThread, AutoArchiveDuration: 1440,
	})
	if err != nil {
		return "", err
	}
	return th.ID, nil
}

func (c *goConn) DeleteThread(ctx context.Context, threadID string) error {
	_, err := c.s.ChannelDelete(threadID)
	return err
}

func (c *goConn) DM(ctx context.Context, userID string) (string, error) {
	ch, err := c.s.UserChannelCreate(userID)
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

func (c *goConn) Download(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("discord file download: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("the file is larger than %d MB", limit>>20)
	}
	return data, nil
}

// unknownChannel reports whether Discord said the channel (a thread) is gone — the
// signal to forget a thread mapping and make it again.
func unknownChannel(err error) bool {
	if err == nil {
		return false
	}
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Message != nil {
		return rest.Message.Code == discordgo.ErrCodeUnknownChannel
	}
	return strings.Contains(strings.ToLower(err.Error()), "unknown channel")
}
