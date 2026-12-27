package public

import "embed"

//go:embed admin.html admin.js admin-icons.js admin-activity.js admin-reorder.js admin-theme.js admin-playback.js admin-metrics.js admin-backup.js admin-upstream.js admin-logs.js admin-series-repair.js admin-id-reset.js vendor web
var Assets embed.FS
