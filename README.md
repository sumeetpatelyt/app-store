# app-store

Self-hosted mini Play Store ("Kaliya Store") at https://store.kaliya.tech.

Stack: Go + Templ + HTMX + Alpine.js + SQLite. One admin uploads APKs (auto-parsed for package, version, icon); visitors browse, search, and download. Each app keeps its 3 newest versions.

See SPEC.md for the full implementation spec, environment variables, deployment, and task checklist.
