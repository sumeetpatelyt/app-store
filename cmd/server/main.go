// Command kaliya-store runs the Kaliya Store web server and small helper
// subcommands used for ops (APK metadata inspection, password hashing).
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/sumeetpatelyt/app-store/internal/apkparse"
	"github.com/sumeetpatelyt/app-store/internal/auth"
	"github.com/sumeetpatelyt/app-store/internal/handlers"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func config() handlers.Config {
	versionLimit := 3
	if v := os.Getenv("VERSION_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			versionLimit = n
		}
	}
	return handlers.Config{
		ListenAddr:        env("LISTEN_ADDR", "127.0.0.1:8095"),
		DBPath:            env("DB_PATH", "data/store.db"),
		APKDir:            env("APK_DIR", "data/apks"),
		StorageBackend:    env("STORAGE_BACKEND", ""),
		AdminHash:         env("ADMIN_PASSWORD_HASH", ""),
		AdminPlain:        env("ADMIN_PASSWORD", ""),
		SessionSecret:     env("SESSION_SECRET", ""),
		SiteURL:           env("SITE_URL", "https://store.kaliya.tech"),
		R2AccountID:       env("R2_ACCOUNT_ID", ""),
		R2Bucket:          env("R2_BUCKET", ""),
		R2AccessKeyID:     env("R2_ACCESS_KEY_ID", ""),
		R2SecretAccessKey: env("R2_SECRET_ACCESS_KEY", ""),
		R2PublicURL:       env("R2_PUBLIC_URL", ""),
		VersionLimit:      versionLimit,
	}
}

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "parse":
			if len(os.Args) != 3 {
				log.Fatal("usage: kaliya-store parse <file.apk>")
			}
			info, err := apkparse.Parse(os.Args[2])
			if err != nil {
				log.Fatal(err)
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			enc.Encode(info)
			return
		case "hashpass":
			if len(os.Args) != 3 {
				log.Fatal("usage: kaliya-store hashpass <password>")
			}
			hash, err := auth.GenerateHash(os.Args[2])
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(hash)
			return
		case "secret":
			s, err := auth.RandomSecret()
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(s)
			return
		case "serve":
			// fall through to serve below
		default:
			log.Fatalf("unknown subcommand %q (use serve|parse|hashpass|secret)", os.Args[1])
		}
	}

	cfg := config()
	srv, err := handlers.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: srv.Routes(),
		// ReadHeaderTimeout prevents Slowloris; no WriteTimeout so that large
		// APK downloads and SSE streams are never cut off mid-flight.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	log.Printf("kaliya-store listening on %s", httpSrv.Addr)
	log.Fatal(httpSrv.ListenAndServe())
}
