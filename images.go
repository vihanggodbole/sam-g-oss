package sam

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// Image is a picture sent with a prompt, such as a photo or screenshot. Data
// holds the file's bytes (base64 in JSON). It is saved in history with its
// prompt and sent to the model on every later request until compaction
// summarizes it as "[image]".
type Image struct {
	MediaType string `json:"media_type"` // image/jpeg, image/png, image/gif or image/webp
	Data      []byte `json:"data"`
}

const (
	maxImages = 20
	// maxImageBytes bounds one image, which the Messages API takes up to 5 MB
	// of base64 on some platforms.
	maxImageBytes = 15 << 18 // 3.75 MiB
	// maxImagesBytes bounds all images of one prompt together, so that they
	// fit within maxRequestFileBytes once encoded.
	maxImagesBytes = maxRequestFileBytes/4*3 - 4096
	// imageCostTokens approximates what a provider counts for one image, so
	// context estimates never treat an image's base64 text as prompt text.
	imageCostTokens = 1500
	imageCostBytes  = imageCostTokens * 5 / 2 // inverse of estimateTokens
)

var imageTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

func validateImages(images []Image) error {
	if len(images) > maxImages {
		return errorf(CodeInvalidArgument, "at most %d images can be sent with one prompt", maxImages)
	}
	total := 0
	for i, img := range images {
		if !slices.Contains(imageTypes, img.MediaType) {
			return errorf(CodeInvalidArgument, "image %d: media_type must be one of %s", i+1, strings.Join(imageTypes, ", "))
		}
		if len(img.Data) == 0 || http.DetectContentType(img.Data) != img.MediaType {
			return errorf(CodeInvalidArgument, "image %d is not a %s file", i+1, img.MediaType)
		}
		if len(img.Data) > maxImageBytes {
			return errorf(CodeInvalidArgument, "image %d is %d bytes; at most %d bytes are allowed. Send a smaller one", i+1, len(img.Data), maxImageBytes)
		}
		total += len(img.Data)
	}
	if total > maxImagesBytes {
		return errorf(CodeInvalidArgument, "images total %d bytes; at most %d bytes can be sent with one prompt. Send smaller or fewer images", total, maxImagesBytes)
	}
	return nil
}

func imagesFit(m resolvedModel, images []Image) error {
	if len(images) > 0 && m.NoImages {
		return errorf(CodeInvalidArgument, "model %q cannot read images; send text, or choose a model that can see images", m.Alias)
	}
	return nil
}

func (img Image) dataURL() string {
	return "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// splitDataURL returns the media type and base64 data of a saved image.
func splitDataURL(u string) (mediaType, data string, ok bool) {
	rest, ok := strings.CutPrefix(u, "data:")
	if !ok {
		return "", "", false
	}
	mediaType, data, ok = strings.Cut(rest, ";base64,")
	return mediaType, data, ok
}

// withImageNotes marks where images were when only text can be sent.
func withImageNotes(text string, n int) string {
	notes := strings.Repeat(" [image]", n)
	if text == "" {
		return strings.TrimPrefix(notes, " ")
	}
	return text + notes
}

// withoutImages replaces pictures and files tools attached with [image] and
// [file NAME] notes for a model that cannot read them, so a session switched
// to one keeps working.
func withoutImages(input []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, len(input))
	for i, raw := range input {
		var item outputItem
		if json.Unmarshal(raw, &item) == nil && item.Type == "message" && item.imageCount() > 0 {
			raw = item.withoutImages()
		}
		if item.Type == "function_call_output" && item.Output.files() {
			raw = filesAsNotes(raw, item)
		}
		out[i] = raw
	}
	return out
}

// withoutImages is a saved message with its images replaced by notes.
func (it outputItem) withoutImages() json.RawMessage {
	return json.RawMessage(mustJSON(userMessage(withImageNotes(it.text(), it.imageCount()))))
}

// imageBytes is the encoded size of a saved message's images.
func (it outputItem) imageBytes() int {
	n := 0
	for _, c := range it.Content {
		if c.Type == "input_image" {
			n += len(c.ImageURL)
		}
	}
	return n
}

// imageCount counts the image parts of a saved message.
func (it outputItem) imageCount() int {
	n := 0
	for _, c := range it.Content {
		if c.Type == "input_image" {
			n++
		}
	}
	return n
}
