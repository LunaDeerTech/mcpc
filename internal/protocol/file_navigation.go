package protocol

const FileNavigationCapability = "file_navigation"

type DirectoryRequest struct {
	Path         string `json:"path"`
	Limit        int    `json:"limit,omitempty"`
	Cursor       string `json:"cursor,omitempty"`
	ValidateOnly bool   `json:"validate_only,omitempty"`
}
