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
	Keys   []string `json:"keys,omitempty" jsonschema:"key chord: ctrl/control, alt/option, shift, meta/cmd/command/win/super, enter/return, tab, escape/esc, backspace, delete/del, space, arrows (left or ArrowLeft etc.), home, end, pageup/pgup, pagedown/pgdn, f1-f12, or a single ASCII letter/digit"`
	Text   string   `json:"text,omitempty" jsonschema:"Unicode text to type; maximum 16384 UTF-8 bytes"`
}

type ComputerScreenshot struct {
	MIMEType        string `json:"mime_type"`
	Data            []byte `json:"data"`
	Width           int    `json:"width"`
	Height          int    `json:"height"`
	CoordinateSpace string `json:"coordinate_space"`
	OriginX         int    `json:"origin_x,omitempty"`
	OriginY         int    `json:"origin_y,omitempty"`
}

// ComputerRegion is a rectangle in unscaled, primary-display pixels.
type ComputerRegion struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// Crops use a distinct wire operation so an older Luna can never silently
// send the entire screen for a region request.
const ComputerScreenshotRegion = "computer_screenshot_region"

const ComputerActionObserve = "computer_action_observe"

type ComputerActionResult struct {
	Action          string              `json:"action"`
	Completed       bool                `json:"completed"`
	Screenshot      *ComputerScreenshot `json:"screenshot,omitempty"`
	ScreenshotError string              `json:"screenshot_error,omitempty"`
}

type ComputerScreenshotRequest struct {
	Region *ComputerRegion `json:"region,omitempty" jsonschema:"optional rectangle on the primary display in pixels (x and y from the top left; positive width and height)"`
}

type ComputerRequest struct {
	ComputerActionRequest
	ComputerScreenshotRequest
}

const MaxComputerImageBytes = 4 << 20
