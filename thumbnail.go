package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"time"

	"github.com/buckket/go-blurhash"
	"github.com/rs/zerolog"
	"go.mau.fi/util/ffmpeg"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const thumbnailMaxSize = 800
const thumbnailTimeout = 30 * time.Second
const thumbnailMaxSourceBytes = 64 * 1024 * 1024
const thumbnailMaxSourcePixels = 64 * 1000 * 1000

var errUnsupportedMedia = errors.New("unsupported media")

type Thumbnail struct {
	URL      id.ContentURIString `json:"url,omitempty"`
	Info     *event.FileInfo     `json:"info,omitempty"`
	Blurhash string              `json:"blurhash"`
}

func (fs *FeedServ) addThumbnails(log zerolog.Logger, evt *event.Event) {
	ctx, cancel := context.WithTimeout(log.WithContext(context.Background()), thumbnailTimeout)
	defer cancel()
	content := evt.Content.Raw
	if newContent, ok := content["m.new_content"].(map[string]any); ok {
		content = newContent
	}
	fs.addMediaThumbnail(ctx, content)
	fs.addLinkPreviewThumbnails(ctx, content)
}

func (fs *FeedServ) addMediaThumbnail(ctx context.Context, content map[string]any) {
	msgType, _ := content["msgtype"].(string)
	if msgType != string(event.MsgImage) && msgType != string(event.MsgVideo) {
		return
	}
	log := zerolog.Ctx(ctx)
	url, _ := content["url"].(string)
	if url == "" {
		log.Debug().Bool("encrypted", content["file"] != nil).Msg("Not adding thumbnail to media without plain URL")
		return
	}
	info, _ := content["info"].(map[string]any)
	if info["thumbnail_url"] != nil || info["thumbnail_file"] != nil {
		return
	}
	mimeType, _ := info["mimetype"].(string)
	thumbnail, err := fs.getThumbnail(ctx, id.ContentURIString(url), mimeType, msgType == string(event.MsgVideo))
	if err != nil {
		log.Err(err).Str("url", url).Msg("Failed to create thumbnail for media")
		return
	} else if thumbnail.Blurhash == "" {
		return
	}
	if info == nil {
		info = make(map[string]any)
		content["info"] = info
	}
	if thumbnail.URL != "" {
		info["thumbnail_url"] = thumbnail.URL
		info["thumbnail_info"] = thumbnail.Info
	}
	info["xyz.amorgan.blurhash"] = thumbnail.Blurhash
}

func (fs *FeedServ) addLinkPreviewThumbnails(ctx context.Context, content map[string]any) {
	previews, _ := content["com.beeper.linkpreviews"].([]any)
	for _, rawPreview := range previews {
		preview, ok := rawPreview.(map[string]any)
		if !ok {
			continue
		}
		imageURL, _ := preview["og:image"].(string)
		if imageURL == "" || preview["beeper:image:encryption"] != nil || preview["matrix:image:blurhash"] != nil {
			continue
		}
		mimeType, _ := preview["og:image:type"].(string)
		thumbnail, err := fs.getThumbnail(ctx, id.ContentURIString(imageURL), mimeType, false)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("url", imageURL).Msg("Failed to create thumbnail for link preview")
			continue
		} else if thumbnail.Blurhash == "" {
			continue
		}
		if thumbnail.URL != "" {
			preview["og:image"] = thumbnail.URL
			preview["og:image:width"] = thumbnail.Info.Width
			preview["og:image:height"] = thumbnail.Info.Height
			preview["og:image:type"] = thumbnail.Info.MimeType
			preview["matrix:image:size"] = thumbnail.Info.Size
		}
		preview["matrix:image:blurhash"] = thumbnail.Blurhash
	}
}

func (fs *FeedServ) getThumbnail(ctx context.Context, source id.ContentURIString, mimeType string, isVideo bool) (*Thumbnail, error) {
	parsedSource, err := source.Parse()
	if err != nil {
		return nil, fmt.Errorf("failed to parse URL: %w", err)
	}
	cacheType := fmt.Sprintf("com.beeper.feedserv_thumbnail.%s.%s", parsedSource.Homeserver, parsedSource.FileID)
	var cached Thumbnail
	err = fs.Client.GetAccountData(cacheType, &cached)
	if err == nil {
		return &cached, nil
	} else if !errors.Is(err, mautrix.MNotFound) {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get cached thumbnail")
	}
	thumbnail, createErr := fs.createThumbnail(ctx, parsedSource, mimeType, isVideo)
	if errors.Is(createErr, errUnsupportedMedia) && ctx.Err() == nil {
		thumbnail = &Thumbnail{}
	} else if createErr != nil {
		return nil, createErr
	}
	err = fs.Client.SetAccountData(cacheType, thumbnail)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to cache thumbnail")
	}
	if createErr != nil {
		return nil, createErr
	}
	return thumbnail, nil
}

func (fs *FeedServ) downloadThumbnailSource(ctx context.Context, source id.ContentURI) ([]byte, error) {
	reader, err := fs.Media.DownloadContext(ctx, source)
	if err != nil {
		return nil, fmt.Errorf("failed to download: %w", err)
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, thumbnailMaxSourceBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to download: %w", err)
	} else if len(data) > thumbnailMaxSourceBytes {
		return nil, fmt.Errorf("%w: file is over %d bytes", errUnsupportedMedia, thumbnailMaxSourceBytes)
	}
	return data, nil
}

func (fs *FeedServ) createThumbnail(ctx context.Context, source id.ContentURI, mimeType string, isVideo bool) (*Thumbnail, error) {
	data, err := fs.downloadThumbnailSource(ctx, source)
	if err != nil {
		return nil, err
	}
	if isVideo {
		if !ffmpeg.Supported() {
			return nil, fmt.Errorf("ffmpeg not found")
		}
		data, err = ffmpeg.ConvertBytes(ctx, data, ".jpg", nil, []string{"-vf", "thumbnail", "-frames:v", "1", "-update", "1", "-f", "image2"}, mimeType)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to extract frame: %w", errUnsupportedMedia, err)
		}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decode image: %w", errUnsupportedMedia, err)
	} else if cfg.Width*cfg.Height > thumbnailMaxSourcePixels {
		return nil, fmt.Errorf("%w: image is %dx%d", errUnsupportedMedia, cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to decode image: %w", errUnsupportedMedia, err)
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	needsThumbnail := isVideo || width > thumbnailMaxSize || height > thumbnailMaxSize
	if width > thumbnailMaxSize || height > thumbnailMaxSize {
		if width > height {
			width, height = thumbnailMaxSize, max(height*thumbnailMaxSize/width, 1)
		} else {
			width, height = max(width*thumbnailMaxSize/height, 1), thumbnailMaxSize
		}
		dst := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.CatmullRom.Scale(dst, dst.Rect, img, img.Bounds(), draw.Src, nil)
		img = dst
	}
	var thumbnail Thumbnail
	thumbnail.Blurhash, err = blurhash.Encode(4, 3, img)
	if err != nil {
		return nil, fmt.Errorf("failed to encode blurhash: %w", err)
	}
	if !needsThumbnail {
		return &thumbnail, nil
	}
	var buf bytes.Buffer
	thumbnailMime := "image/jpeg"
	if opaqueImg, ok := img.(interface{ Opaque() bool }); ok && !opaqueImg.Opaque() {
		thumbnailMime = "image/png"
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: jpeg.DefaultQuality})
	}
	if err != nil {
		return nil, fmt.Errorf("failed to encode thumbnail: %w", err)
	} else if !isVideo && buf.Len() >= len(data) {
		return &thumbnail, nil
	}
	resp, err := fs.Client.UploadBytes(buf.Bytes(), thumbnailMime)
	if err != nil {
		return nil, fmt.Errorf("failed to upload thumbnail: %w", err)
	}
	thumbnail.URL = resp.ContentURI.CUString()
	thumbnail.Info = &event.FileInfo{
		MimeType: thumbnailMime,
		Width:    width,
		Height:   height,
		Size:     buf.Len(),
	}
	return &thumbnail, nil
}
