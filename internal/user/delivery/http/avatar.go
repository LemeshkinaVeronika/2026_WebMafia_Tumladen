package http

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
)

const (
	maxAvatarSize        = 5 << 20
	maxAvatarFormMemory  = 64 << 10
	maxAvatarRequestSize = maxAvatarSize + maxAvatarFormMemory
	maxAvatarDimension   = 4096
	maxAvatarPixels      = 16 << 20
)

var (
	errInvalidAvatar    = errors.New("avatar must be a valid PNG, JPEG, GIF or WebP image")
	errAvatarTooLarge   = errors.New("avatar exceeds the 5 MiB size limit")
	errAvatarDimensions = errors.New("avatar dimensions exceed the 4096 by 4096 limit")
)

type validatedAvatar struct {
	file        io.Reader
	filename    string
	size        int64
	contentType string
}

// Neither the filename nor the multipart Content-Type is trusted. Only the
// detected raster format supplies the MIME type and extension sent to storage.
func (h *Handler) validateAvatar(file io.Reader) (validatedAvatar, error) {
	data, err := io.ReadAll(io.LimitReader(file, maxAvatarSize+1))
	if err != nil {
		return validatedAvatar{}, errInvalidAvatar
	}
	if len(data) > maxAvatarSize {
		return validatedAvatar{}, errAvatarTooLarge
	}

	contentType := http.DetectContentType(data)
	var extension string
	switch contentType {
	case "image/png":
		extension = ".png"
	case "image/jpeg":
		extension = ".jpg"
	case "image/gif":
		extension = ".gif"
	case "image/webp":
		extension = ".webp"
	default:
		return validatedAvatar{}, errInvalidAvatar
	}
	if !h.isAllowedAvatarContentType(contentType) {
		return validatedAvatar{}, errInvalidAvatar
	}

	if contentType == "image/webp" {
		width, height, err := webpDimensions(data)
		if err != nil {
			return validatedAvatar{}, err
		}
		if !validAvatarDimensions(width, height) {
			return validatedAvatar{}, errAvatarDimensions
		}
	} else {
		config, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return validatedAvatar{}, errInvalidAvatar
		}
		// Check dimensions before Decode allocates the uncompressed pixel buffer.
		if !validAvatarDimensions(config.Width, config.Height) {
			return validatedAvatar{}, errAvatarDimensions
		}
		if _, _, err := image.Decode(bytes.NewReader(data)); err != nil {
			return validatedAvatar{}, errInvalidAvatar
		}
	}

	return validatedAvatar{
		file:        bytes.NewReader(data),
		filename:    "avatar" + extension,
		size:        int64(len(data)),
		contentType: contentType,
	}, nil
}

func validAvatarDimensions(width, height int) bool {
	return width > 0 && height > 0 && width <= maxAvatarDimension && height <= maxAvatarDimension &&
		int64(width)*int64(height) <= maxAvatarPixels
}

// WebP has no standard-library decoder. Validate its RIFF envelope and the
// dimensions in its VP8/VP8L/VP8X header, preserving animated and lossless files.
// These bytes are only ever served with the canonical image/webp MIME type.
func webpDimensions(data []byte) (int, int, error) {
	if len(data) < 20 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" ||
		uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return 0, 0, errInvalidAvatar
	}
	hasImagePayload := false
	for offset := 12; offset < len(data); {
		if len(data)-offset < 8 {
			return 0, 0, errInvalidAvatar
		}
		size := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		paddedSize := size + size%2
		if paddedSize > uint64(len(data)-offset-8) {
			return 0, 0, errInvalidAvatar
		}
		switch string(data[offset : offset+4]) {
		case "VP8 ":
			hasImagePayload = hasImagePayload || size >= 10
		case "VP8L":
			hasImagePayload = hasImagePayload || size >= 5
		case "ANMF":
			hasImagePayload = hasImagePayload || size >= 24
		}
		offset += 8 + int(paddedSize)
	}
	if !hasImagePayload {
		return 0, 0, errInvalidAvatar
	}

	size := int(binary.LittleEndian.Uint32(data[16:20]))
	chunk := data[20 : 20+size]
	switch string(data[12:16]) {
	case "VP8 ":
		if len(chunk) < 10 || chunk[0]&1 != 0 || !bytes.Equal(chunk[3:6], []byte{0x9d, 0x01, 0x2a}) {
			return 0, 0, errInvalidAvatar
		}
		return int(binary.LittleEndian.Uint16(chunk[6:8]) & 0x3fff),
			int(binary.LittleEndian.Uint16(chunk[8:10]) & 0x3fff), nil
	case "VP8L":
		if len(chunk) < 5 || chunk[0] != 0x2f || chunk[4]&0xe0 != 0 {
			return 0, 0, errInvalidAvatar
		}
		bits := binary.LittleEndian.Uint32(chunk[1:5])
		return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, nil
	case "VP8X":
		if len(chunk) != 10 || len(data) <= 30 {
			return 0, 0, errInvalidAvatar
		}
		return littleEndianUint24(chunk[4:7]) + 1, littleEndianUint24(chunk[7:10]) + 1, nil
	default:
		return 0, 0, errInvalidAvatar
	}
}

func littleEndianUint24(data []byte) int {
	return int(data[0]) | int(data[1])<<8 | int(data[2])<<16
}

func writeAvatarRequestError(w http.ResponseWriter, err error) {
	var sizeError *http.MaxBytesError
	if errors.As(err, &sizeError) || errors.Is(err, errAvatarTooLarge) {
		http.Error(w, errAvatarTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, errInvalidAvatar) || errors.Is(err, errAvatarDimensions) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Error(w, "invalid request", http.StatusBadRequest)
}

func removeMultipartFiles(r *http.Request) {
	if r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
}
