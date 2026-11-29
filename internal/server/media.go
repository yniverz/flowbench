package server

import "mime"

// The distroless image has no /etc/mime.types and Go's built-in table lacks most audio formats. Without these,
// FLAC/Opus results would be served as application/octet-stream, which Safari refuses to play.
func init() {
	for ext, typ := range map[string]string{
		".mp3":  "audio/mpeg",
		".flac": "audio/flac",
		".opus": "audio/ogg",
		".ogg":  "audio/ogg",
		".wav":  "audio/wav",
		".m4a":  "audio/mp4",
		".aac":  "audio/aac",
		".mp4":  "video/mp4",
		".webm": "video/webm",
		".mov":  "video/quicktime",
	} {
		_ = mime.AddExtensionType(ext, typ)
	}
}
