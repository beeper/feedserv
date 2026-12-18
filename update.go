package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
)

func (fs *FeedServ) HandleFeedEvent(_ mautrix.EventSource, evt *event.Event) {
	log := fs.Log.With().
		Str("event_id", evt.ID.String()).
		Str("sender", evt.Sender.String()).
		Str("room_id", evt.RoomID.String()).
		Str("action", "new message").
		Logger()
	feed, ok := fs.Config.feedsByRoomID[evt.RoomID]
	if !ok {
		log.Debug().Msg("Dropping event in feed without room")
		return
	}
	log = log.With().Str("feed_id", feed.id).Logger()
	log.Debug().Msg("Received new event in feed room")

	fs.addThumbnails(log, evt)

	feed.updateLock.Lock()
	defer feed.updateLock.Unlock()

	feed.pushEvent(log, evt)

	fs.regenerateFeed(feed, log)

	if err := fs.purgeCloudflareCache(feed); err != nil {
		log.Error().Err(err).Msg("Failed to purge Cloudflare cache")
	}
}

func (feed *FeedConfig) pushEvent(log zerolog.Logger, evt *event.Event) {
	content := evt.Content.AsMessage()
	if edits := content.RelatesTo.GetReplaceID(); edits != "" {
		log = log.With().Str("edit_target_event_id", edits.String()).Logger()
		existingEvt, found := feed.entries.Get(edits)
		if !found {
			log.Warn().Msg("Couldn't find edit target event")
			return
		} else if existingEvt.Sender != evt.Sender {
			log.Warn().
				Str("orig_sender", existingEvt.Sender.String()).
				Msg("Dropping edit of message by different sender")
			return
		} else if content.NewContent == nil {
			log.Warn().Msg("Dropping edit without new content")
			return
		} else {
			log.Info().
				Str("original_event_id", existingEvt.ID.String()).
				Msg("Overriding content of original event with edit")
			if newRaw, ok := evt.Content.Raw["m.new_content"].(map[string]any); ok {
				if relatesTo, ok := existingEvt.Content.Raw["m.relates_to"]; ok {
					newRaw["m.relates_to"] = relatesTo
				}
				existingEvt.Content.Raw = newRaw
			}
			existingEvt.Content.Parsed = content.NewContent
			existingEvt.Type = evt.Type
			existingEvt.Mautrix.EditedAt = time.UnixMilli(evt.Timestamp).UTC()
			existingEvt.Mautrix.LastEditID = evt.ID
		}
	} else if _, found := feed.entries.Get(evt.ID); found {
		log.Debug().Msg("Dropping duplicate event already in feed")
	} else {
		feed.entries.Push(evt.ID, evt)
	}
}

func (fs *FeedServ) regenerateFeed(feed *FeedConfig, log zerolog.Logger) {
	log.Debug().Msg("Regenerating feed")
	start := time.Now()

	oldJSONHash := feed.jsonHash
	var err error
	feed.json, feed.jsonHash, err = fs.generateJSONFeed(feed)
	if err != nil {
		log.Err(err).Msg("Failed to generate JSON feed")
		return
	}

	gorillaFeed := fs.generateGorillaFeed(feed)
	var buf bytes.Buffer
	if err = gorillaFeed.WriteRss(&buf); err != nil {
		log.Err(err).Msg("Failed to generate RSS feed")
	} else {
		feed.rss = buf.Bytes()
		feed.rssHash = fmt.Sprintf(`"%x"`, sha256.Sum256(feed.rss))
	}
	buf = bytes.Buffer{}
	if err = gorillaFeed.WriteAtom(&buf); err != nil {
		log.Err(err).Msg("Failed to generate Atom feed")
	} else {
		feed.atom = buf.Bytes()
		feed.atomHash = fmt.Sprintf(`"%x"`, sha256.Sum256(feed.atom))
	}

	feed.lastUpdate = time.Now().UTC()
	log.Info().
		Str("old_json_hash", oldJSONHash).
		Str("new_json_hash", feed.jsonHash).
		Int("item_count", feed.entries.Size()).
		Dur("duration", time.Since(start)).
		Msg("Feed updated successfully")
}

var cloudflareClient = &http.Client{Timeout: time.Second * 10}

type cloudflarePurgeRequest struct {
	Files []string `json:"files"`
}

func (fs *FeedServ) purgeCloudflareCache(feed *FeedConfig) error {
	if fs.Config.CloudflareToken == "" {
		return nil
	}

	data := cloudflarePurgeRequest{[]string{
		fs.Config.PublicURL + feed.id,
		fs.Config.PublicURL + feed.id + ".json",
		fs.Config.PublicURL + feed.id + ".rss",
		fs.Config.PublicURL + feed.id + ".atom",
	}}
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}

	url := "https://api.cloudflare.com/client/v4/zones/" + fs.Config.CloudflareZoneID + "/purge_cache"
	log.Debug().Msgf("Calling Cloudflare purge: %s with body: %s", url, body)

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+fs.Config.CloudflareToken)

	resp, err := cloudflareClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	log.Debug().Int("status_code", resp.StatusCode).Msg("Got Cloudflare purge response")

	return nil
}
