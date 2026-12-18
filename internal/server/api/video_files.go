package api

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/internal/server/videoread"
	"github.com/looplj/axonhub/llm"
)

func (h *OpenAIHandlers) SetResponsesFileGrants(grants []videoread.Grant) {
	for _, handler := range []*ChatCompletionHandlers{h.ResponseCompletionHandlers, h.CompactHandlers} {
		if handler != nil && handler.ChatCompletionOrchestrator != nil {
			handler.ChatCompletionOrchestrator.FileGrants = grants
		}
	}
}

func fileError(c *gin.Context, code int, msg string) {
	c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"message": msg, "type": "file_error"}})
}

func (h *OpenAIHandlers) DeleteVideoFile(c *gin.Context) {
	key, ok := contexts.GetAPIKey(c.Request.Context())
	id := c.Param("file_id")
	if !ok || !h.videoFiles.Delete(videoread.Owner{Project: key.ProjectID, User: key.UserID, Key: key.ID}, id) {
		fileError(c, 404, "file not found")
		return
	}
	c.JSON(200, gin.H{"id": id, "object": "file", "deleted": true})
}

func (h *OpenAIHandlers) UploadVideoFile(c *gin.Context) {
	ctx := c.Request.Context()
	key, ok := contexts.GetAPIKey(ctx)
	if !ok || key.ID == 0 || key.ProjectID == 0 {
		fileError(c, 404, "file not found")
		return
	}
	policy, err := h.SystemService.ChannelSetting(ctx)
	if err != nil {
		fileError(c, 503, "video settings unavailable")
		return
	}
	eligible := false
	if !policy.CodexVideoReadSuspended {
		models, err := h.ModelService.ListEnabledModels(ctx)
		if err != nil {
			fileError(c, 503, "model availability unknown")
			return
		}
	findChannel:
		for _, model := range models {
			for _, match := range model.DiscoveryMatches() {
				for _, conn := range match.Connections {
					if !orchestrator.VideoReadEnabled(conn.Channel, policy) {
						continue
					}
					for _, entry := range conn.Models {
						if llm.CodexModelFamily(entry.ActualModel) == "gpt-6.3-astra" {
							eligible = true
							break findChannel
						}
					}
				}
			}
		}
	}
	if !eligible {
		fileError(c, 404, "file not found")
		return
	}
	owner := videoread.Owner{Project: key.ProjectID, User: key.UserID, Key: key.ID}
	uploadMP4(c, h.videoFiles, owner)
}

func uploadMP4(c *gin.Context, store *videoread.Store, o videoread.Owner) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, videoread.MaxFile+(64<<10))
	reader, err := c.Request.MultipartReader()
	if err != nil {
		fileError(c, 400, "expected multipart/form-data")
		return
	}
	var file videoread.File
	purpose := false
	keep := false
	defer func() {
		if file.ID != "" && !keep {
			store.Delete(o, file.ID)
		}
	}()
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			uploadError(c, err)
			return
		}
		switch part.FormName() {
		case "purpose":
			v, err := io.ReadAll(io.LimitReader(part, 10))
			if err != nil || purpose || part.FileName() != "" || string(v) != "user_data" {
				fileError(c, 400, "expected one purpose=user_data")
				return
			}
			purpose = true
		case "file":
			name := filepath.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
			if file.ID != "" || len(name) > 255 || !strings.EqualFold(filepath.Ext(name), ".mp4") {
				fileError(c, 400, "expected a single .mp4 file")
				return
			}
			file, err = store.Put(o, name, part)
			if err != nil {
				uploadError(c, err)
				return
			}
		default:
			fileError(c, 400, "unexpected multipart field")
			return
		}
	}
	if file.ID == "" || !purpose || c.Request.Context().Err() != nil {
		fileError(c, 400, "file and purpose=user_data are required")
		return
	}
	c.JSON(200, file)
	keep = c.Request.Context().Err() == nil
}

func uploadError(c *gin.Context, err error) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig) || errors.Is(err, videoread.ErrSize):
		fileError(c, 413, videoread.ErrSize.Error())
	case errors.Is(err, videoread.ErrLimit):
		fileError(c, 429, err.Error())
	case errors.Is(err, videoread.ErrFull):
		fileError(c, 503, err.Error())
	default:
		fileError(c, 400, videoread.ErrFormat.Error())
	}
}
