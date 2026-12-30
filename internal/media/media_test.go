package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/shitianyaa/alonabot-plugin-nitter/internal/model"
)

func TestPrepareTweetVideoPrioritySizeDowngradeAndCleanup(t *testing.T) {
	// 最小合法 MP4/JPEG 头字节用于绕过文本检测。
	bigMP4 := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, make([]byte, 2048)...)
	smallMP4 := append([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, make([]byte, 200)...)
	jpegBytes := append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, make([]byte, 100)...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/high.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(bigMP4)
		case "/low.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(smallMP4)
		case "/thumb.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dl := &Downloader{MediaHTTP: srv.Client(), AllowPrivate: true}
	tw := model.Tweet{
		ID: "1",
		Media: []model.MediaItem{
			{Kind: model.MediaImage, URL: srv.URL + "/thumb.jpg"},
			{
				Kind:         model.MediaVideo,
				URL:          srv.URL + "/high.mp4",
				ThumbnailURL: srv.URL + "/thumb.jpg",
				Variants: []model.MediaVariant{
					{URL: srv.URL + "/high.mp4", Bitrate: 2000000},
					{URL: srv.URL + "/low.mp4", Bitrate: 500000},
				},
			},
		},
	}

	files, cleanup, err := dl.PrepareTweet(context.Background(), tw, PrepareOptions{
		SendImages:   true,
		SendVideos:   true,
		Quality:      "high",
		MaxSizeBytes: 1024, // 高码率超限，自动降档到低码率
		TempDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("PrepareTweet failed: %v", err)
	}
	if len(files) != 1 || files[0].Kind != model.MediaVideo {
		t.Fatalf("expected 1 downgraded video (cover skipped), got %+v", files)
	}
	path := files[0].Path
	cleanup()
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp file %s to be deleted by cleanup", path)
	}
}
