module github.com/LunaDeerTech/mcpc

go 1.26

require (
	github.com/coder/websocket v1.8.12
	github.com/go-chi/chi/v5 v5.0.12
	github.com/google/uuid v1.6.0
	github.com/jezek/xgb v1.3.1
	github.com/modelcontextprotocol/go-sdk v1.6.0
	github.com/segmentio/asm v1.2.1
	golang.org/x/oauth2 v0.36.0
	golang.org/x/sys v0.46.0
	modernc.org/sqlite v1.29.10
	nhooyr.io/websocket v1.8.11
)

replace github.com/coder/websocket => ./third_party/coder-websocket

require (
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/segmentio/encoding v0.5.4 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	modernc.org/libc v1.49.3 // indirect
	modernc.org/mathutil v1.6.0 // indirect
	modernc.org/memory v1.8.0 // indirect
)
