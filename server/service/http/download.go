package http

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/pkg/errors"
	ffmpeg_go "github.com/warmans/ffmpeg-go/v2"
	"github.com/warmans/rsk-search/pkg/archive"
	"github.com/warmans/rsk-search/pkg/data"
	"github.com/warmans/rsk-search/pkg/gif"
	"github.com/warmans/rsk-search/pkg/mediacache"
	"github.com/warmans/rsk-search/pkg/meta"
	"github.com/warmans/rsk-search/pkg/models"
	"github.com/warmans/rsk-search/pkg/quota"
	"github.com/warmans/rsk-search/pkg/store/rw"
	"github.com/warmans/rsk-search/pkg/util"
	"github.com/warmans/rsk-search/service/config"
	"github.com/warmans/rsk-search/service/metrics"
	"go.uber.org/zap"
)

type partialFileOptions struct {
	stripID3     bool
	wantFormat   string
	extendOrTrim time.Duration
	shift        time.Duration
}

type partialFileOption func(opts *partialFileOptions)

func withoutID3Metadata(enabled bool) partialFileOption {
	return func(opts *partialFileOptions) {
		opts.stripID3 = enabled
	}
}

func withShift(shift time.Duration) partialFileOption {
	return func(opts *partialFileOptions) {
		opts.shift = shift
	}
}

func withExtendOrTrim(extendOrTrim time.Duration) partialFileOption {
	return func(opts *partialFileOptions) {
		opts.extendOrTrim = extendOrTrim
	}
}

func withOutputFormat(format string) partialFileOption {
	return func(opts *partialFileOptions) {
		opts.wantFormat = format
	}
}

func resolvePartialFileOptions(opts []partialFileOption) *partialFileOptions {
	options := &partialFileOptions{}
	for _, v := range opts {
		v(options)
	}
	return options
}

var DownloadsOverQuota = errors.New("download quota exceeded")

func NewDownloadService(
	logger *zap.Logger,
	serviceConfig config.SearchServiceConfig,
	rwStoreConn *rw.Conn,
	httpMetrics *metrics.HTTPMetrics,
	episodeCache *data.EpisodeCache,
	mediaCache *mediacache.Cache,
	archiveStore *archive.Store,
) (*DownloadService, error) {

	partials := map[string][]string{}
	files, err := os.ReadDir(serviceConfig.VideoPartialsBasePath)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".mp4") {
			continue
		}
		actorName := strings.Split(f.Name(), "-")[0]
		if _, ok := partials[actorName]; !ok {
			partials[actorName] = []string{f.Name()}
		} else {
			partials[actorName] = append(partials[actorName], f.Name())
		}
	}

	return &DownloadService{
		logger:        logger.With(zap.String("component", "downloads-http-server")),
		serviceConfig: serviceConfig,
		rwStoreConn:   rwStoreConn,
		httpMetrics:   httpMetrics,
		episodeCache:  episodeCache,
		mediaCache:    mediaCache,
		videoPartials: partials,
		archiveStore:  archiveStore,
	}, nil
}

type DownloadService struct {
	logger        *zap.Logger
	serviceConfig config.SearchServiceConfig
	rwStoreConn   *rw.Conn
	httpMetrics   *metrics.HTTPMetrics
	episodeCache  *data.EpisodeCache
	mediaCache    *mediacache.Cache
	videoPartials map[string][]string
	archiveStore  *archive.Store
}

func (c *DownloadService) RegisterHTTP(ctx context.Context, router *mux.Router) {
	router.Path("/dl/archive/episodes-json.zip").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadJSONArchive)))
	router.Path("/dl/archive/episodes-plaintext.zip").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadPlaintextArchive)))
	router.Path("/dl/archive/file/{name}").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadArchiveFile)))

	router.Path("/dl/episode/{episode}.json").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadEpisodeJSON)))
	router.Path("/dl/episode/{episode}.txt").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadEpisodePlaintext)))

	router.Path("/dl/media/sprite/{episode_id}.jpg").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadVideoSprite)))
	router.Path("/dl/media/file/{name}").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadFile)))
	router.Path("/dl/media/{episode_id}.{format}").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadEpisodeMedia)))
	router.Path("/dl/sprite/{episode_id}.jpg").Handler(handlers.RecoveryHandler()(http.HandlerFunc(c.DownloadVideoSprite)))

}

func (c *DownloadService) DownloadJSONArchive(resp http.ResponseWriter, req *http.Request) {
	resp.Header().Set("Content-Disposition", "attachment; filename=episodes-json.zip")
	resp.Header().Set("Content-Type", "application/zip")
	http.ServeFile(resp, req, path.Join(c.serviceConfig.FilesBasePath, "gen", "episodes-json.zip"))
}

func (c *DownloadService) DownloadPlaintextArchive(resp http.ResponseWriter, req *http.Request) {
	resp.Header().Set("Content-Disposition", "attachment; filename=episodes-plaintext.zip")
	resp.Header().Set("Content-Type", "application/zip")
	http.ServeFile(resp, req, path.Join(c.serviceConfig.FilesBasePath, "gen", "episodes-plaintext.zip"))
}

// checkDownloadQuota verifies that serving a download of estimatedBytes would
// not exceed the monthly bandwidth quota. It records nothing; the bytes
// actually served are recorded via recordDownloadUsage once the response has
// been written.
func (c *DownloadService) checkDownloadQuota(ctx context.Context, estimatedBytes int64) error {
	c.logger.Debug("Checking download quota", zap.Int64("estimated_bytes", estimatedBytes))

	fileMib := quota.BytesAsMib(estimatedBytes)
	if fileMib == 0 {
		return nil
	}
	return c.rwStoreConn.WithStoreNoTx(func(s *rw.Store) error {
		_, currentMib, err := s.GetMediaStatsForCurrentMonth(ctx)
		if err != nil {
			// a cancelled request kills the query server-side; there is nothing
			// to enforce anymore so let the request proceed
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || strings.HasSuffix(err.Error(), "driver: bad connection") {
				return nil
			}
			return errors.Wrap(err, "failed to get current usage")
		}
		c.httpMetrics.OutboundMediaQuotaRemaining.Set(quota.BandwidthQuotaInMiB - currentMib)
		if currentMib+fileMib > quota.BandwidthQuotaInMiB {
			return DownloadsOverQuota
		}
		return nil
	})
}

// recordDownloadUsage records the bytes that were actually served against the
// monthly bandwidth quota. It must be called after the response has been
// written, e.g. using the count from a countingResponseWriter.
func (c *DownloadService) recordDownloadUsage(ctx context.Context, mediaType string, fileID string, bytesWritten int64) {
	fileMib := quota.BytesAsMib(bytesWritten)
	if fileMib <= 0 {
		return
	}

	// the request context may already be canceled if the client disconnected
	// mid-download, but the bytes were still served so they must be recorded.
	recordCtx := context.WithoutCancel(ctx)

	if err := c.rwStoreConn.WithStoreNoTx(func(s *rw.Store) error {
		if err := s.IncrementMediaAccessLog(recordCtx, mediaType, fileID, fileMib); err != nil {
			return errors.Wrap(err, "failed to increment access log bytes")
		}
		return nil
	}); err != nil {
		c.logger.Error(
			"Failed to record download usage",
			zap.Error(err),
			zap.String("episode", fileID),
			zap.Int64("num_bytes", bytesWritten),
		)
	}
	c.httpMetrics.OutboundMediaBytesTotal.Set(float64(bytesWritten))
}

func (c *DownloadService) servePartialAudioFile(
	req *http.Request,
	resp http.ResponseWriter,
	episode *models.Transcript,
	mp3Path string,
	startTimestamp time.Duration,
	endTimestamp time.Duration,
	opts ...partialFileOption,
) error {

	options := resolvePartialFileOptions(opts)

	var format, mimeType string
	var writeData func(ss time.Duration, to time.Duration, w io.Writer) error

	switch options.wantFormat {
	case "gif":
		dialog, err := dialogForGif(episode, req.URL.Query().Get("pos"), startTimestamp, endTimestamp)
		if err == nil {
			dialog, err = dialogWithText(dialog, req.URL.Query()["text"])
		}
		if err != nil {
			// nothing has been written yet so the client can still be told what was wrong
			http.Error(resp, err.Error(), http.StatusBadRequest)
			return err
		}
		segments, _ := gif.Plan(gifLines(dialog))
		if len(segments) == 0 {
			return fmt.Errorf("no dialog found to create a gif from")
		}

		format = "gif"
		mimeType = "image/gif"
		writeData = func(_ time.Duration, _ time.Duration, w io.Writer) error {
			return c.renderGif(req.Context(), segments, w)
		}
	case "webm":
		format = "webm"
		mimeType = "video/webm"
		writeData = func(ss time.Duration, to time.Duration, w io.Writer) error {
			input := []*ffmpeg_go.Stream{
				ffmpeg_go.Input(
					mp3Path,
					ffmpeg_go.KwArgs{
						"ss": fmt.Sprintf("%0.2f", startTimestamp.Seconds()),
						"to": fmt.Sprintf("%0.2f", endTimestamp.Seconds()),
					},
				),
				ffmpeg_go.Input("assets/default-lg.jpg"),
			}

			return ffmpeg_go.
				Output(
					input,
					"pipe:",
					ffmpeg_go.KwArgs{
						"_map_0": "0:a",
						"_map_1": "1:v",
						"vf":     "scale=220:220",
						"format": "webm",
					},
				).
				WithOutput(w, os.Stderr).
				Run()
		}
	default:
		format = "mp3"
		mimeType = "audio/mpeg"
		writeData = func(ss time.Duration, to time.Duration, w io.Writer) error {

			outputArgs := ffmpeg_go.KwArgs{
				"format": "mp3",
				"acodec": "copy",
			}
			if options.stripID3 {
				outputArgs["map_metadata"] = "-1"
			}

			return ffmpeg_go.
				Input(mp3Path,
					ffmpeg_go.KwArgs{
						"ss": fmt.Sprintf("%0.2f", ss.Seconds()+options.shift.Seconds()),
						"to": fmt.Sprintf("%0.2f", to.Seconds()+options.shift.Seconds()+options.extendOrTrim.Seconds()),
					}).
				Output("pipe:", outputArgs).WithOutput(w, os.Stderr).Run()
		}
	}

	if req.Header.Get("Range") == "" {
		// just return the whole file
		resp.WriteHeader(http.StatusOK)
		resp.Header().Set("Content-Type", mimeType)
		resp.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-%s-%s.%s", episode.ID(), startTimestamp.String(), endTimestamp.String(), format))
		return writeData(startTimestamp, endTimestamp, resp)
	}

	// If they client is asking for a range, there doesn't seem to be a way to efficiently stream the data.
	// Most solutions just buffer in memory to get a ReadSeeker. A temp file seems preferable since memory is
	// more scarce than disk.

	partial, err := os.CreateTemp(os.TempDir(), fmt.Sprintf("partial-*.%s", format))
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		if err := os.Remove(path.Join(partial.Name())); err != nil {
			c.logger.Error("failed to remove temporary file", zap.Error(err), zap.String("path", partial.Name()))
		}
	}()
	defer func(partial *os.File) {
		err := partial.Close()
		if err != nil {
			c.logger.Error("failed to close file ", zap.Error(err))
		}
	}(partial)

	if err := writeData(startTimestamp, endTimestamp, partial); err != nil {
		_ = partial.Close()
		return fmt.Errorf("failed to extract data: %w", err)
	}

	resp.Header().Set("Content-Type", mimeType)
	resp.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s-%s-%s.%s", episode.ID(), startTimestamp.String(), endTimestamp.String(), format))
	http.ServeContent(resp, req, path.Base(partial.Name()), time.Now(), partial)
	return nil
}

func (c *DownloadService) DownloadEpisodeMedia(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	episodeID, ok := vars["episode_id"]
	if !ok {
		http.Error(resp, "No episode identifier given", http.StatusBadRequest)
		return
	}
	wantFormat, ok := vars["format"]
	if !ok || (wantFormat != "mp3" && wantFormat != "gif" && wantFormat != "webm") {
		http.Error(resp, "only mp3, webm and gif are supported", http.StatusBadRequest)
		return
	}

	episode, err := c.episodeCache.GetEpisode(episodeID, true)
	if err != nil {
		if errors.Is(err, data.ErrNotFound) {
			http.Error(resp, "Episode not found", http.StatusNotFound)
			return
		}
		http.Error(resp, "Failed to fetch episode metadata", http.StatusInternalServerError)
		return
	}
	if (wantFormat == "mp3" || wantFormat == "webm") && episode.Media.AudioFileName == "" {
		http.Error(resp, "this episode doesn't have audio available", http.StatusNotFound)
		return
	}

	var mediaFilePath string
	if req.URL.Query().Get("remastered") == "1" && episode.Media.RemasteredAudioFileName != "" {
		mediaFilePath = path.Join(c.serviceConfig.MediaBasePath, "episode", episode.Media.RemasteredAudioFileName)
	} else {
		mediaFilePath = path.Join(c.serviceConfig.MediaBasePath, "episode", episode.Media.AudioFileName)
	}

	// partial file download
	if req.URL.Query().Has("pos") || req.URL.Query().Has("ts") {

		stripID3Tags := req.URL.Query().Get("strip_tags")

		var extendOrTrimDuration time.Duration
		var shiftDuration time.Duration

		if extendOrTrim := req.URL.Query().Get("extend"); extendOrTrim != "" {
			extendOrTrimDuration, err = time.ParseDuration(extendOrTrim)
			if err != nil {
				http.Error(resp, "Invalid extend duration requested: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		if shift := req.URL.Query().Get("shift"); shift != "" {
			shiftDuration, err = time.ParseDuration(shift)
			if err != nil {
				http.Error(resp, "Invalid shift duration requested: "+err.Error(), http.StatusBadRequest)
				return
			}
		}

		//determine the time range to export
		var startTimestamp, endTimestamp time.Duration
		if pos := req.URL.Query().Get("pos"); pos != "" {
			startTimestamp, endTimestamp, _, err = episode.GetDialogAtPosition(pos)
			if err != nil {
				http.Error(resp, "invalid position specification", http.StatusBadRequest)
				return
			}
		} else {
			if ts := req.URL.Query().Get("ts"); ts != "" {
				startTimestamp, endTimestamp, err = parseTsParam(ts)
				if err != nil {
					http.Error(resp, fmt.Sprintf("invalid timestamp specification: %s", ts), http.StatusBadRequest)
					return
				}
				if endTimestamp == 0 {
					if episode.Media.AudioDurationMs > 0 {
						endTimestamp = time.Duration(episode.Media.AudioDurationMs) * time.Millisecond
					} else {
						http.Error(resp, "end timestamp must be specified", http.StatusBadRequest)
						return
					}
				}
			} else {
				http.Error(resp, "either position range (pos) or timestamp range (ts) must be specified", http.StatusBadRequest)
				return
			}
		}
		var customText *string
		if req.URL.Query().Has("custom_text") {
			customTextParam := strings.TrimSpace(req.URL.Query().Get("custom_text"))
			if customTextParam != "" {
				if len(customTextParam) > 200 {
					http.Error(resp, "custom_text cannot be more than 200 characters", http.StatusBadRequest)
					return
				}
				customText = util.ToPtr(customTextParam)
			} else {
				customText = util.ToPtr("")
			}
		}

		c.logger.Debug(
			"Exporting partial file",
			zap.String("episode_id", episode.ShortID()),
			zap.String("format", wantFormat),
			zap.Duration("start", startTimestamp),
			zap.Duration("end", endTimestamp),
			zap.Stringp("custom_text", customText),
		)

		if episode.Media.VideoFileName != "" {
			switch wantFormat {
			// serve partial video
			case "gif":
				countingResp := NewCountingResponseWriter(resp)
				c.downloadGif(req.Context(), countingResp, episode, startTimestamp, endTimestamp, customText, req.URL.Query()["text"])
				c.recordDownloadUsage(req.Context(), "gif", episode.ShortID(), countingResp.BytesWritten())
				return
				// serve partial audio
			default:
				http.Error(resp, "Unknown format requested for video media", http.StatusBadRequest)
				return
			}
		}

		// audio file
		if wantFormat != "mp3" && wantFormat != "webm" && wantFormat != "gif" {
			http.Error(resp, "Only audio can be exported without either pos or ts specified", http.StatusBadRequest)
			return
		}

		// the estimate is only used to reject requests that would exceed the quota;
		// the bytes actually served are recorded once the response is complete.
		if err := c.checkDownloadQuota(
			req.Context(),
			calculateDownloadQuotaUsage(episode, endTimestamp-startTimestamp),
		); err != nil {
			if errors.Is(err, DownloadsOverQuota) {
				c.logger.Debug(err.Error())
			} else {
				c.logger.Error(
					"Download quota check failed",
					zap.String("file", episode.ShortID()),
					zap.String("format", wantFormat),
					zap.Error(err),
				)
				http.Error(resp, "Failed to calculate bandwidth quota", http.StatusInternalServerError)
			}
			return
		}
		countingResp := NewCountingResponseWriter(resp)
		if err = c.servePartialAudioFile(
			req,
			countingResp,
			episode,
			mediaFilePath,
			startTimestamp,
			endTimestamp,
			withoutID3Metadata(stripID3Tags == "true"),
			withOutputFormat(wantFormat),
			withShift(shiftDuration),
			withExtendOrTrim(extendOrTrimDuration),
		); err != nil {
			c.logger.Error("Failed to serve partial audio file", zap.Error(err))
		}
		c.recordDownloadUsage(req.Context(), wantFormat, episode.ShortID(), countingResp.BytesWritten())
		return

	}

	// whole audio file

	c.logger.Debug(
		"Exporting full file",
		zap.String("format", wantFormat),
		zap.String("episode_id", episode.ShortID()),
		zap.String("file_path", mediaFilePath),
	)

	fileStat, err := os.Stat(mediaFilePath)
	if err != nil {
		c.logger.Error("Failed to find media file", zap.String("path", mediaFilePath))
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}
	if err := c.checkDownloadQuota(req.Context(), fileStat.Size()); err != nil {
		if errors.Is(err, DownloadsOverQuota) {
			http.Error(resp, "Bandwidth quota exhausted", http.StatusTooManyRequests)
		} else {
			c.logger.Error("Download quota check failed", zap.Error(err))
			http.Error(resp, "Failed to calculate bandwidth quota", http.StatusInternalServerError)
		}
		return
	}
	countingResp := NewCountingResponseWriter(resp)
	http.ServeFile(countingResp, req, mediaFilePath)
	c.recordDownloadUsage(req.Context(), wantFormat, episode.ShortID(), countingResp.BytesWritten())
}

func (c *DownloadService) DownloadFile(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	fileName, ok := vars["name"]
	if !ok {
		http.Error(resp, "No episode identifier given", http.StatusBadRequest)
		return
	}

	fileName = path.Base(fileName)
	if fileName == "/" {
		http.Error(resp, "Invalid filename", http.StatusBadRequest)
		return
	}

	filePath := path.Join(c.serviceConfig.MediaBasePath, "file", fileName)

	fileStat, err := os.Stat(filePath)
	if err != nil {
		c.logger.Error("Failed to find media file", zap.String("path", filePath))
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}

	if err = c.checkDownloadQuota(req.Context(), fileStat.Size()); err != nil {
		if errors.Is(err, DownloadsOverQuota) {
			c.logger.Debug(err.Error())
			http.Error(resp, "Bandwidth quota exhausted", http.StatusTooManyRequests)
		} else {
			c.logger.Error("Download quota check failed", zap.Error(err))
			http.Error(resp, "Failed to calculate bandwidth quota", http.StatusInternalServerError)
		}
		return
	}

	countingResp := NewCountingResponseWriter(resp)
	http.ServeFile(countingResp, req, filePath)
	c.recordDownloadUsage(req.Context(), "file", fileName, countingResp.BytesWritten())
}

func (c *DownloadService) downloadGif(ctx context.Context, resp http.ResponseWriter, episode *models.Transcript, startTimestamp time.Duration, endTimestamp time.Duration, customText *string, text []string) {

	c.logger.Debug("Exporting gif", zap.Duration("start", startTimestamp), zap.Duration("end", endTimestamp), zap.Stringp("custom_text", customText), zap.Int("num_lines_with_text", len(text)))

	clipDuration := endTimestamp - startTimestamp
	if clipDuration > gif.MaxDuration {
		// clip dialog to the maximum
		endTimestamp = startTimestamp + gif.MaxDuration
	}
	cacheKey := fmt.Sprintf("%s-%s-%s.gif", episode.ShortID(), startTimestamp.String(), endTimestamp.String())
	startTime := time.Now()

	// a gif with changed text is for one request only so it must not be cached
	disableCaching := len(text) > 0
	dialog := reSplitDialog(episode.GetDialogContentAtTimestampRange(startTimestamp, endTimestamp))
	if len(text) > 0 {
		lines, err := dialogWithText(episode.GetDialogAtTimestampRange(startTimestamp, endTimestamp), text)
		if err != nil {
			http.Error(resp, err.Error(), http.StatusBadRequest)
			return
		}
		dialog = reSplitDialog(dialogContent(lines))
	}
	if customText != nil {
		disableCaching = true
		if *customText == "" {
			dialog = []string{}
		} else {
			dialog = strings.Split(*customText, "\n")
		}
	}

	cacheHit, err := c.mediaCache.Get(cacheKey, resp, disableCaching, func(writer io.Writer) error {

		//todo: write content type headers?

		err := ffmpeg_go.
			Input(path.Join(c.serviceConfig.MediaBasePath, "video", episode.Media.VideoFileName),
				ffmpeg_go.KwArgs{
					"ss": fmt.Sprintf("%0.2f", startTimestamp.Seconds()),
					"to": fmt.Sprintf("%0.2f", endTimestamp.Seconds()),
				}).
			Output("pipe:",
				ffmpeg_go.KwArgs{
					"format": "gif",
					"filter_complex": fmt.Sprintf(
						"[0:v]drawtext=text='%s':expansion=none:fontcolor=white:fontsize=16:box=1:boxcolor=black@0.5:boxborderw=5:x=(w-text_w)/2:y=(h-(text_h+10))",
						util.FfmpegSanitizeDrawtext(FormatGifText(56, dialog)),
					),
				},
			).WithOutput(writer, os.Stderr).Run()
		if err != nil {
			c.logger.Error("ffmpeg failed", zap.Error(err))
			return err
		}
		return nil
	})
	if err != nil {
		http.Error(resp, err.Error(), http.StatusInternalServerError)
		c.logger.Error("cache fetch failed", zap.Error(err))
		return
	}
	if cacheHit {
		c.logger.Info("Cache hit", zap.Duration("time taken", time.Since(startTime)), zap.String("cache_key", cacheKey))
	} else {
		c.logger.Info("Cache miss", zap.Duration("time taken", time.Since(startTime)), zap.String("cache_key", cacheKey))
	}
}

// DownloadVideoSprite returns a sprite containing a single frame for each position stitched together into a
// single image.
func (c *DownloadService) DownloadVideoSprite(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	episodeID, ok := vars["episode_id"]
	if !ok {
		http.Error(resp, "No dialog identifier given", http.StatusBadRequest)
		return
	}
	ep, err := c.episodeCache.GetEpisode(episodeID, true)
	if errors.Is(err, data.ErrNotFound) || ep == nil {
		http.Error(resp, fmt.Sprintf("unknown episode ID: %s", episodeID), http.StatusNotFound)
		return
	}
	if ep.Media.VideoFileName == "" {
		http.Error(resp, fmt.Sprintf("episode has no video: %s", episodeID), http.StatusBadRequest)
		return
	}
	filePath := path.Join(c.serviceConfig.MediaBasePath, "image", "sprite", episodeID+".jpg")
	fileStat, err := os.Stat(filePath)
	if err != nil {
		c.logger.Error("Failed to find media file", zap.String("path", filePath))
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}

	if err = c.checkDownloadQuota(req.Context(), fileStat.Size()); err != nil {
		if errors.Is(err, DownloadsOverQuota) {
			c.logger.Debug(err.Error())
			http.Error(resp, "Bandwidth quota exhausted", http.StatusTooManyRequests)
		} else {
			c.logger.Error("Download quota check failed", zap.Error(err))
			http.Error(resp, "Failed to calculate bandwidth quota", http.StatusInternalServerError)
		}
		return
	}
	countingResp := NewCountingResponseWriter(resp)
	http.ServeFile(countingResp, req, filePath)
	c.recordDownloadUsage(req.Context(), "sprite", path.Base(filePath), countingResp.BytesWritten())
}

func (c *DownloadService) DownloadEpisodeJSON(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	episode, ok := vars["episode"]
	if !ok {
		http.Error(resp, "No episode identifier given", http.StatusBadRequest)
		return
	}
	if !meta.IsValidEpisodeID(episode) {
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}
	fileName := fmt.Sprintf("%s.json", episode)
	resp.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", fileName))
	resp.Header().Set("Content-Type", "application/json")
	http.ServeFile(resp, req, path.Join(c.serviceConfig.FilesBasePath, "data", "episodes", fileName))
}

func (c *DownloadService) DownloadEpisodePlaintext(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	episode, ok := vars["episode"]
	if !ok {
		http.Error(resp, "No episode identifier given", http.StatusBadRequest)
		return
	}
	if !meta.IsValidEpisodeID(episode) {
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}
	fileName := fmt.Sprintf("%s.txt", episode)
	resp.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%s", fileName))
	resp.Header().Set("Content-Type", "text/plain")
	http.ServeFile(resp, req, path.Join(c.serviceConfig.FilesBasePath, "gen", "plaintext", fileName))
}

func (c *DownloadService) getVideoPartialName(actor string) string {
	if names, ok := c.videoPartials[actor]; ok && len(names) > 0 {
		return names[rand.IntN(len(names))]
	}
	return "xfm.jpg"
}

// dialogForGif returns the dialog a gif is made from. A request that identifies the
// dialog by position gets exactly those lines. One that gives a timestamp range gets
// every line starting within it, which cannot tell apart lines that start at the same
// moment e.g. a song marker and the first line after it.
func dialogForGif(episode *models.Transcript, position string, startTimestamp time.Duration, endTimestamp time.Duration) ([]models.Dialog, error) {
	if position != "" {
		return episode.GetDialogLinesAtPosition(position)
	}
	return episode.GetDialogAtTimestampRange(startTimestamp, endTimestamp), nil
}

// dialogWithText replaces the text of each line with the matching entry of text. An entry
// must be given for every line, as the bot does for a gif whose lines have been edited.
func dialogWithText(dialog []models.Dialog, text []string) ([]models.Dialog, error) {
	if len(text) == 0 {
		return dialog, nil
	}
	if len(text) != len(dialog) {
		return nil, fmt.Errorf("expected text for %d lines but got %d", len(dialog), len(text))
	}
	length := 0
	for _, line := range text {
		length += len(line)
	}
	if length > gif.MaxTextLength {
		return nil, fmt.Errorf("the text of a gif cannot be longer than %d bytes", gif.MaxTextLength)
	}
	for i, line := range text {
		dialog[i].Content = line
	}
	return dialog, nil
}

func dialogContent(dialog []models.Dialog) []string {
	content := make([]string, len(dialog))
	for i, d := range dialog {
		content[i] = d.Content
	}
	return content
}

func gifLines(dialog []models.Dialog) []gif.Line {
	lines := make([]gif.Line, 0, len(dialog))
	for _, d := range dialog {
		lines = append(lines, gif.Line{
			Actor: d.Actor,
			Text:  d.Content,
			Start: d.Timestamp,
			End:   d.Timestamp + d.Duration,
		})
	}
	return lines
}

const gifRenderTimeout = 30 * time.Second

// renderGif stitches together one clip per segment so that each line of dialog
// is shown, with the clip matching its actor, for the duration of the line.
func (c *DownloadService) renderGif(ctx context.Context, segments []gif.Segment, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, gifRenderTimeout)
	defer cancel()

	args := gifArgs(segments, func(actor string) string {
		return path.Join(c.serviceConfig.VideoPartialsBasePath, c.getVideoPartialName(actor))
	})
	c.logger.Debug("Rendering gif", zap.String("cmd", strings.Join(append([]string{"ffmpeg"}, args...), " ")))

	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stdout = w
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("gif render was interrupted: %w", ctxErr)
		}
		return fmt.Errorf("gif render failed: %w", err)
	}
	return nil
}

const (
	// gifClipSeekRange is the part of a clip within which a line is started. Every clip is
	// longer than this, so a start is always a real position in the clip.
	gifClipSeekRange = 5 * time.Second

	// gifSeekGap is how far a line's start is kept from the start of the same actor's
	// previous line, so that their lines don't show the same animation.
	gifSeekGap = time.Second
)

// randomSeekAfter chooses where a line starts within its actor's clip. The start is
// random and, if the actor's previous line started at prev, at least gifSeekGap from it.
func randomSeekAfter(prev time.Duration, hasPrev bool) time.Duration {
	span := gifClipSeekRange
	if hasPrev {
		// a gap on both sides of prev, one of which is wrapped around the end of the range
		span -= 2 * gifSeekGap
	}
	seek := time.Duration(rand.IntN(int(span/time.Millisecond))) * time.Millisecond
	if hasPrev {
		// wrapping around keeps every start outside the gap around prev equally likely
		seek = (prev + gifSeekGap + seek) % gifClipSeekRange
	}
	return seek
}

// gifArgs builds the ffmpeg arguments that render the segments as a single gif
// to stdout. Each segment is looped to fill the duration of its line, overlaid
// with its text and concatenated with the segments around it. The clips are
// looped because a line is often longer than the clip available for its actor.
func gifArgs(segments []gif.Segment, videoPartial func(actor string) string) []string {
	args := []string{"-hide_banner", "-loglevel", "error"}
	filters := make([]string, 0, len(segments)+1)
	stitched := strings.Builder{}

	// concat refuses to join clips with different pixel aspect ratios, and a gif has square
	// pixels regardless, so they are all normalized before being stitched together.
	normalized := "scale=596:336,setsar=1"

	// an actor keeps the same clip for the whole gif so they don't change scene between
	// lines, but each of their lines starts at a different point in it
	clips := map[string]string{}
	starts := map[string]time.Duration{}
	for i, segment := range segments {
		clip, ok := clips[segment.Actor]
		if !ok {
			clip = videoPartial(segment.Actor)
			clips[segment.Actor] = clip
		}
		if strings.HasSuffix(clip, ".mp4") {
			previous, hasPrevious := starts[segment.Actor]
			start := randomSeekAfter(previous, hasPrevious)
			starts[segment.Actor] = start
			args = append(args, "-stream_loop", "-1", "-ss", fmt.Sprintf("%0.3f", start.Seconds()))
		} else {
			// anything that isn't a video is expected to be a still image
			args = append(args, "-loop", "1")
		}
		args = append(args, "-t", fmt.Sprintf("%0.3f", segment.Duration.Seconds()), "-i", clip)

		// a line whose text has been removed is shown without any text at all
		overlay := ""
		if text := util.FfmpegSanitizeDrawtext(FormatGifText(56, reSplitDialog([]string{segment.Text}))); text != "" {
			overlay = fmt.Sprintf(
				",drawtext=text='%s':expansion=none:fontcolor=white:fontsize=16:box=1:boxcolor=black@0.5:boxborderw=5:x=(w-text_w)/2:y=(h-(text_h+10))",
				text,
			)
		}

		label := fmt.Sprintf("v%d", i)
		filters = append(filters, fmt.Sprintf("[%d:v]%s%s[%s]", i, normalized, overlay, label))
		fmt.Fprintf(&stitched, "[%s]", label)
	}

	output := "[v0]"
	if len(segments) > 1 {
		filters = append(filters, fmt.Sprintf("%sconcat=n=%d:v=1:a=0[out]", stitched.String(), len(segments)))
		output = "[out]"
	}

	return append(args, "-filter_complex", strings.Join(filters, ";"), "-map", output, "-f", "gif", "pipe:")
}

func (c *DownloadService) DownloadArchiveFile(resp http.ResponseWriter, req *http.Request) {
	vars := mux.Vars(req)
	fileName, ok := vars["name"]
	if !ok {
		http.Error(resp, "No episode identifier given", http.StatusBadRequest)
		return
	}

	fileName = path.Clean(path.Base(fileName))
	if fileName == "/" {
		http.Error(resp, "Invalid filename", http.StatusBadRequest)
		return
	}

	valid, err := c.archiveStore.FileExists(fileName)
	if err != nil {
		http.Error(resp, "Failed to process request", http.StatusInternalServerError)
		return
	}
	if !valid {
		http.Error(resp, "Unknown file", http.StatusNotFound)
		return
	}

	filePath := path.Join(c.serviceConfig.ArchiveBasePath, fileName)

	fileStat, err := os.Stat(filePath)
	if err != nil {
		c.logger.Error("Failed to find media file", zap.String("path", filePath))
		http.Error(resp, "Episode not found", http.StatusNotFound)
		return
	}

	if err = c.checkDownloadQuota(req.Context(), fileStat.Size()); err != nil {
		if errors.Is(err, DownloadsOverQuota) {
			c.logger.Debug(err.Error())
			http.Error(resp, "Bandwidth quota exhausted", http.StatusTooManyRequests)
		} else {
			c.logger.Error("Download quota check failed", zap.Error(err))
			http.Error(resp, "Failed to calculate bandwidth quota", http.StatusInternalServerError)
		}
		return
	}

	countingResp := NewCountingResponseWriter(resp)
	http.ServeFile(countingResp, req, filePath)
	c.recordDownloadUsage(req.Context(), "archive_file", fileName, countingResp.BytesWritten())
}

func calculateDownloadQuotaUsage(ep *models.Transcript, duration time.Duration) int64 {
	var bitrate = 320.00 // default to a high bitrate
	if bitrateStr, ok := ep.Meta[models.MetadataTypeBitrateKbps]; ok {
		if bitrateFloat, err := strconv.ParseFloat(bitrateStr, 64); err == nil {
			bitrate = bitrateFloat
		}
	}
	// bit rate needs to be converted into bytes
	return int64((bitrate * duration.Seconds()) / 8)
}

func parseTsParam(ts string) (time.Duration, time.Duration, error) {
	parts := strings.Split(ts, "-")
	var startTs int64
	var endTs int64
	var err error
	if len(parts) > 0 {
		startTs, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid start timestamp %s: %w", ts, err)
		}
	}
	if len(parts) > 1 {
		endTs, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("invalid end timestamp %s: %w", ts, err)
		}
	}
	return time.Duration(startTs) * time.Millisecond, time.Duration(endTs) * time.Millisecond, nil
}

// countingResponseWriter wraps an http.ResponseWriter and counts the bytes
// successfully written to the client. Download quota usage is recorded from
// this count so that range requests and abandoned downloads only record the
// bytes actually served rather than the full file size.
type countingResponseWriter struct {
	http.ResponseWriter
	bytesWritten int64
}

func NewCountingResponseWriter(w http.ResponseWriter) *countingResponseWriter {
	return &countingResponseWriter{ResponseWriter: w}
}

func (w *countingResponseWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytesWritten += int64(n)
	return n, err
}

func (w *countingResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// BytesWritten returns the number of bytes that were written to the client.
func (w *countingResponseWriter) BytesWritten() int64 {
	return w.bytesWritten
}

// FormatGifText
// max length should be 56ish
func FormatGifText(maxLineLength int, lines []string) string {
	text := []string{}
	for _, line := range lines {
		currentLine := []string{}
		for _, word := range strings.Split(line, " ") {
			if lineLength(currentLine)+(len(word)+1) > maxLineLength {
				text = append(text, strings.Join(currentLine, " "))
				currentLine = []string{word}
				continue
			}
			currentLine = append(currentLine, word)
		}
		if len(currentLine) > 0 {
			text = append(text, strings.Join(currentLine, " "))
		}
	}
	return strings.TrimSpace(strings.ReplaceAll(strings.Join(text, "\n"), "'", "’"))
}

func lineLength(line []string) int {
	if len(line) == 0 {
		return 0
	}
	total := 0
	for _, v := range line {
		total += len(v)
	}
	// total + number of spaces that would be in the line
	return total + (len(line) - 1)
}

// ensure each line in the slice is free from linebreak
func reSplitDialog(dialog []string) []string {
	fixed := []string{}
	for _, line := range dialog {
		fixed = append(fixed, strings.Split(line, "\n")...)
	}
	return fixed
}
