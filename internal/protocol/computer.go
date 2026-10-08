package protocol

// ComputerStatus describes the primary display. Coordinates are physical pixels
// relative to its top-left corner, matching the unscaled screenshot.
type ComputerStatus struct {
	Platform         string `json:"platform"`
	Backend          string `json:"backend"`
	CaptureAvailable bool   `json:"capture_available"`
	InputAvailable   bool   `json:"input_available"`
	Width            int    `json:"width"`
	Height           int    `json:"height"`
	Reason           string `json:"reason,omitempty"`
}

type ComputerActionRequest struct {
	Action string   `json:"action" jsonschema:"move, click, double_click, drag, scroll, key, or type"`
	X      *int     `json:"x,omitempty" jsonschema:"primary display pixel x; required for mouse actions"`
	Y      *int     `json:"y,omitempty" jsonschema:"primary display pixel y; required for mouse actions"`
	ToX    *int     `json:"to_x,omitempty" jsonschema:"drag destination pixel x"`
	ToY    *int     `json:"to_y,omitempty" jsonschema:"drag destination pixel y"`
	Button string   `json:"button,omitempty" jsonschema:"left (default), middle, or right"`
	DeltaX int      `json:"delta_x,omitempty" jsonschema:"horizontal scroll ticks; positive scrolls right"`
	DeltaY int      `json:"delta_y,omitempty" jsonschema:"vertical scroll ticks; positive scrolls down"`
	Keys   []string `json:"keys,omitempty" jsonschema:"key chord: ctrl, alt, shift, meta, enter, tab, escape, backspace, delete, space, arrows, home, end, pageup, pagedown, f1-f12, or a single ASCII letter/digit"`
	Text   string   `json:"text,omitempty" jsonschema:"Unicode text to type; maximum 16384 UTF-8 bytes"`
}

type ComputerScreenshot struct {
	MIMEType        string `json:"mime_type"`
	Data            []byte `json:"data"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	CoordinateSpace string `json:"coordinate_space"`
}

const MaxComputerImageBytes = 4 << 20
