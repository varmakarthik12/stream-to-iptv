package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"stream-to-iptv/internal/db"
	"stream-to-iptv/internal/iptv"
	"stream-to-iptv/internal/repository"
	"stream-to-iptv/internal/stream"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

func RegisterRoutes(
	r chi.Router,
	repo *repository.Repository,
	streamMgr *stream.Manager,
	epgService *iptv.EPGService,
	m3uService *iptv.M3UService,
) {
	authHandler := NewAuthHandler(repo)
	apiHandler := NewAPIHandler(repo, streamMgr, epgService, m3uService)

	// Global Middleware
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Universal CORS Setup for Web UI and IPTV Players
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"*"},
		ExposedHeaders:   []string{"Link", "Content-Length", "Content-Range"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	// IPTV Public Endpoints
	r.HandleFunc("/playlist.m3u", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if req.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		token := req.URL.Query().Get("token")
		scheme := "http"
		if req.TLS != nil || req.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		m3uContent, err := m3uService.GeneratePlaylist(req.Host, scheme, token)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/x-mpegURL; charset=utf-8")
		if req.Method == http.MethodHead {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(m3uContent)))
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Write([]byte(m3uContent))
	})

	r.HandleFunc("/epg.xml", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if req.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		epgPath := filepath.Join(db.GetEPGDir(), "generated_epg.xml")
		fi, err := os.Stat(epgPath)
		if os.IsNotExist(err) || (err == nil && (fi.Size() == 0 || req.URL.Query().Get("refresh") == "true" || time.Since(fi.ModTime()) > 4*time.Hour)) {
			_ = epgService.GenerateMergedEPG()
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		http.ServeFile(w, req, epgPath)
	})

	r.HandleFunc("/epg.xml.gz", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if req.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		epgGzPath := filepath.Join(db.GetEPGDir(), "generated_epg.xml.gz")
		fi, err := os.Stat(epgGzPath)
		if os.IsNotExist(err) || (err == nil && (fi.Size() == 0 || req.URL.Query().Get("refresh") == "true" || time.Since(fi.ModTime()) > 4*time.Hour)) {
			_ = epgService.GenerateMergedEPG()
		}
		w.Header().Set("Content-Type", "application/x-gzip")
		http.ServeFile(w, req, epgGzPath)
	})

	// Stream Files: /stream/{slug}/{filename}
	r.HandleFunc("/stream/*", func(w http.ResponseWriter, req *http.Request) {
		// Set universal streaming CORS headers
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")

		if req.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		subPath := strings.TrimPrefix(req.URL.Path, "/stream/")
		parts := strings.Split(strings.Trim(subPath, "/"), "/")
		if len(parts) == 0 || parts[0] == "" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}

		slug := parts[0]
		filename := ""
		if len(parts) > 1 {
			filename = filepath.Base(parts[1])
		} else {
			filename = slug + ".m3u8"
		}

		if filename == "." || filename == "/" || filename == "\\" {
			http.Error(w, "Invalid path", http.StatusBadRequest)
			return
		}

		ext := strings.ToLower(filepath.Ext(filename))
		if ext != ".m3u8" && ext != ".ts" {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// Verify stream exists and is enabled
		st, err := repo.GetStreamBySlug(slug)
		if err != nil || !st.Enabled {
			http.Error(w, "Stream not found or disabled", http.StatusNotFound)
			return
		}

		// Touch stream to wake FFmpeg if idle/on-demand
		streamMgr.Touch(slug)

		// Serve loading bumper segment
		if filename == "loading.ts" {
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "public, max-age=10")
			target := filepath.Join(db.GetDataDir(), "loading.ts")
			if _, err := os.Stat(target); os.IsNotExist(err) {
				_ = stream.EnsureLoadingBumper(db.GetDataDir())
			}
			http.ServeFile(w, req, target)
			return
		}

		// Serve HLS manifest with cold-start transition handling
		if ext == ".m3u8" {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")

			isPreview := req.URL.Query().Get("preview") == "1"
			waitTimeout := 8 * time.Second

			ready, shouldDiscontinuity := streamMgr.WaitForStreamReady(req.Context(), slug, waitTimeout)
			if !ready {
				if req.Context().Err() != nil {
					return
				}
				if isPreview {
					status, errMsg := streamMgr.GetStreamState(slug)
					w.Header().Set("Content-Type", "application/json")
					if status == "error" {
						w.WriteHeader(http.StatusBadGateway)
						if req.Method != http.MethodHead {
							_ = json.NewEncoder(w).Encode(map[string]string{
								"status": status,
								"error":  errMsg,
							})
						}
						return
					}
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusServiceUnavailable)
					if req.Method != http.MethodHead {
						_ = json.NewEncoder(w).Encode(map[string]string{
							"status":  status,
							"message": "Stream is still starting",
						})
					}
					return
				}

				// FFmpeg is still cold-starting: serve dynamic loading bumper playlist with sliding buffer
				bumperPlaylist := streamMgr.GenerateDynamicLoadingPlaylist(slug)
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(bumperPlaylist)))
				w.WriteHeader(http.StatusOK)
				if req.Method != http.MethodHead {
					w.Write([]byte(bumperPlaylist))
				}
				return
			}

			// Stream is ready on disk
			playlistPath := filepath.Join(db.GetStreamsDir(), slug, filename)
			if shouldDiscontinuity || streamMgr.GetLiveSeqOffset(slug) > 0 {
				data, err := os.ReadFile(playlistPath)
				if err == nil {
					content := streamMgr.PrepareLivePlaylist(slug, string(data), shouldDiscontinuity)
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
					w.WriteHeader(http.StatusOK)
					if req.Method != http.MethodHead {
						w.Write([]byte(content))
					}
					return
				}
			}

			http.ServeFile(w, req, playlistPath)
			return
		}

		// Serve TS media segments (no-store prevents stale segment_000.ts caching after on-demand restarts)
		segmentPath := filepath.Join(db.GetStreamsDir(), slug, filename)
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, req, segmentPath)
	})

	// Logos serving: /logos/{filename}
	r.Handle("/logos/*", http.StripPrefix("/logos", http.FileServer(http.Dir(db.GetLogosDir()))))

	// REST API Routes
	r.Route("/api", func(api chi.Router) {
		// Public Auth & Setup
		api.Get("/setup/status", authHandler.SetupStatus)
		api.Post("/setup", authHandler.Setup)
		api.Post("/auth/login", authHandler.Login)
		api.Post("/auth/logout", authHandler.Logout)

		// Protected Admin Routes
		api.Group(func(protected chi.Router) {
			protected.Use(authHandler.RequireAuth)

			protected.Get("/auth/me", authHandler.Me)

			// Streams
			protected.Get("/streams", apiHandler.ListStreams)
			protected.Post("/streams", apiHandler.CreateStream)
			protected.Get("/streams/{id}", apiHandler.GetStream)
			protected.Put("/streams/{id}", apiHandler.UpdateStream)
			protected.Delete("/streams/{id}", apiHandler.DeleteStream)
			protected.Post("/streams/{id}/start", apiHandler.StartStreamAction)
			protected.Post("/streams/{id}/stop", apiHandler.StopStreamAction)
			protected.Get("/streams/{id}/logs", apiHandler.GetStreamLogs)

			// Categories
			protected.Get("/categories", apiHandler.ListCategories)
			protected.Post("/categories", apiHandler.CreateCategory)
			protected.Put("/categories/{id}", apiHandler.UpdateCategory)
			protected.Delete("/categories/{id}", apiHandler.DeleteCategory)

			// Logos
			protected.Get("/logos", apiHandler.ListLogos)
			protected.Post("/logos/upload", apiHandler.UploadLogo)
			protected.Post("/logos/import-url", apiHandler.ImportLogoURL)
			protected.Delete("/logos/{id}", apiHandler.DeleteLogo)

			// EPG
			protected.Get("/epg-sources", apiHandler.ListEPGSources)
			protected.Post("/epg-sources", apiHandler.CreateEPGSource)
			protected.Post("/epg-sources/bulk", apiHandler.BulkCreateEPGSources)
			protected.Put("/epg-sources/{id}", apiHandler.UpdateEPGSource)
			protected.Delete("/epg-sources/{id}", apiHandler.DeleteEPGSource)
			protected.Post("/epg-sources/{id}/refresh", apiHandler.RefreshEPGSource)
			protected.Get("/epg-sources/channels", apiHandler.SearchEPGChannels)

			// Settings & System
			protected.Get("/settings", apiHandler.GetSettings)
			protected.Put("/settings", apiHandler.UpdateSettings)
			protected.Get("/system/status", apiHandler.GetSystemStatus)
		})
	})
}
