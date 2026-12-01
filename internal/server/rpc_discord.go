package server

import (
	"context"
	"time"

	"atlas/internal/integrations/discord"
	"atlas/internal/settings"
)

// registerDiscord wires the Discord channel RPCs: connection status, pairing,
// a token test and the threads agents opened (the settings page's Integrations tab).
func (s *Server) registerDiscord() {
	a := s.App
	rpc(s, "discord.status", func(ctx context.Context, _ none) (map[string]any, error) {
		st, d := a.Ext.Discord.State()
		cfg := settings.Load(ctx, a.Settings, settings.KeyDiscord, discord.Config{MirrorNotices: true})
		topics, _ := a.Ext.Discord.Topics(ctx, 50) // best-effort: no threads opened yet is not an error
		if topics == nil {
			topics = []map[string]any{}
		}
		return map[string]any{"state": st, "detail": d, "paired": cfg.OwnerID != "", "owner_id": cfg.OwnerID,
			"channel_id": cfg.ChannelID, "pair_code": cfg.PairCode, "topics": topics}, nil
	})
	rpc(s, "discord.pair", func(ctx context.Context, _ none) (string, error) { return a.Ext.Discord.NewPairCode(ctx) })
	rpc(s, "discord.unpair", func(ctx context.Context, _ none) (bool, error) {
		c := settings.Load(ctx, a.Settings, settings.KeyDiscord, discord.Config{MirrorNotices: true})
		c.OwnerID, c.PairCode = "", ""
		return true, a.Settings.Set(ctx, settings.KeyDiscord, c)
	})
	rpc(s, "discord.test", func(ctx context.Context, r struct {
		Token string `json:"token"`
	}) (string, error) {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return a.Ext.Discord.Test(cctx, r.Token)
	})
	// discord.topic_delete removes one thread from the channel (and the list); forget_only drops it
	// from the list without touching Discord.
	rpc(s, "discord.topic_delete", func(ctx context.Context, r struct {
		ThreadID   string `json:"thread_id"`
		ForgetOnly bool   `json:"forget_only"`
	}) (bool, error) {
		return true, a.Ext.Discord.RemoveTopic(ctx, r.ThreadID, r.ForgetOnly)
	})
}
