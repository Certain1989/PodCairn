package podcairn

const (
	maxFileNameLen = 80
	coverFilename  = "cover.jpg"
)

// SanitizeFilename converts a title into a filesystem-safe string.
func SanitizeFilename(title string) string {
	return sanitizeName(title, "episode", maxFileNameLen)
}
