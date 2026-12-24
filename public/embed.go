package public

import "embed"

//go:embed admin.html admin.js admin-icons.js admin-activity.js admin-reorder.js admin-theme.js admin-playback.js admin-metrics.js admin-backup.js vendor web
var Assets embed.FS
