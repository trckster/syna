function phase(s) {
  if (!s || s.connection_state === "daemon_unavailable") return "unavailable"
  if (s.connection_state === "workspace_purged") return "purged"
  if (s.connection_state === "degraded" || s.last_error) return "error"
  if (s.connection_state === "blocked_nonempty") return "blocked"
  var a = s.activity || {}
  if (a.uploading > 0 && a.downloading > 0) return "transferring"
  if (a.downloading > 0) return "downloading"
  if (a.uploading > 0) return "uploading"
  if (a.scanning > 0) return "scanning"
  if (s.connection_state === "authenticating") return "connecting"
  if (s.connection_state === "catching_up" || s.connection_state === "needs_bootstrap") return "restoring"
  if (a.syncing > 0) return "syncing"
  if (s.connection_state === "disconnected") return "disconnected"
  if (s.connection_state !== "live") return "unknown"
  if (s.pending_ops > 0) return "pending"
  if ((s.warnings || []).length || (s.issues || []).length) return "warning"
  return s.activity ? "ready" : "legacy"
}

function icon(p) {
  switch (p) {
  case "ready": return "✓"
  case "downloading": return "↓"
  case "uploading": return "↑"
  case "transferring": return "↕"
  case "error": case "purged": return "!"
  case "blocked": case "warning": return "⚠"
  case "disconnected": case "unavailable": return "○"
  case "unknown": case "legacy": return "?"
  default: return "↻"
  }
}

function details(s) {
  if (!s) return ""
  var lines = []
  if (s.last_error) lines.push(String(s.last_error).slice(0, 2048))
  var warnings = (s.warnings || []).slice(0, 10)
  for (var i = 0; i < warnings.length; i++) lines.push(String(warnings[i]).slice(0, 2048))
  return lines.join("\n")
}

function roots(s) {
  return ((s && s.tracked_roots) || []).filter(function(r) {
    return r.state !== "removed"
  }).slice(0, 50)
}
