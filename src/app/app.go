package app

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"github.com/andybalholm/brotli"
	lru "github.com/hashicorp/golang-lru"
	"go-http-server/param"
	"go-http-server/util"
	"golang.org/x/exp/slices"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	params             *param.Params
	server             *http.Server
	cache              *lru.TwoQueueCache
	listenAndServe     func(*http.Server) error
	authLoggerInstance *slog.Logger
	authLoggerOnce     sync.Once
}

type ResponseItem struct {
	Name        string
	Path        string
	ModTime     time.Time
	Content     []byte
	ContentType string
}

type Compression int

const (
	None Compression = iota
	Gzip
	Brotli
)

func cacheKey(compression Compression, requestedPath string) string {
	return strconv.Itoa(int(compression)) + "|" + requestedPath
}

func NewApp(params *param.Params) App {
	return NewAppWithListenAndServe(params, nil)
}

func NewAppWithListenAndServe(params *param.Params, listenAndServe func(*http.Server) error) App {
	var cache *lru.TwoQueueCache = nil
	var err error

	if params.CacheEnabled {
		cache, err = lru.New2Q(params.CacheBuffer)
		if err != nil {
			panic(err)
		}
	}

	if listenAndServe == nil {
		listenAndServe = func(server *http.Server) error {
			return server.ListenAndServe()
		}
	}

	return App{
		params:             params,
		server:             nil,
		cache:              cache,
		listenAndServe:     listenAndServe,
		authLoggerInstance: nil,
	}
}

func (app *App) ShouldSkipCompression(filePath string) bool {
	ext := strings.ToLower(filepath.Ext(filePath))
	for _, blocked := range app.params.NoCompress {
		if strings.ToLower(blocked) == ext {
			return true
		}
	}
	return false
}

func (app *App) CompressFiles() {
	if !app.params.Gzip && !app.params.Brotli {
		return
	}
	err := filepath.Walk(app.params.Directory, func(filePath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		ext := path.Ext(filePath)
		if ext == ".br" || ext == ".gz" {
			return nil
		}

		if app.ShouldSkipCompression(filePath) {
			return nil
		}

		if info.Size() > app.params.Threshold {
			data, _ := os.ReadFile(filePath)

			if app.params.Gzip {
				newName := filePath + ".gz"
				file, _ := os.Create(newName)

				writer := gzip.NewWriter(file)

				_, _ = writer.Write(data)
				_ = writer.Close()
			}

			if app.params.Brotli {
				newName := filePath + ".br"
				file, _ := os.Create(newName)

				writer := brotli.NewWriter(file)

				_, _ = writer.Write(data)
				_ = writer.Close()
			}
		}

		return nil
	})

	if err != nil {
		panic(err)
	}
}

func (app *App) GetOrCreateResponseItem(requestedPath string, compression Compression, actualContentType *string) (*ResponseItem, int) {
	return app.getOrCreateResponseItemWithOpener(requestedPath, compression, actualContentType, nil)
}

func (app *App) getOrCreateResponseItemWithOpener(requestedPath string, compression Compression, actualContentType *string, opener func(string, string) (http.File, error)) (*ResponseItem, int) {
	if opener == nil {
		opener = func(dirPath, fileName string) (http.File, error) {
			dir := http.Dir(dirPath)
			return dir.Open(fileName)
		}
	}

	rootIndexPath := path.Join(app.params.Directory, "index.html")

	switch compression {
	case Gzip:
		requestedPath = requestedPath + ".gz"
	case Brotli:
		requestedPath = requestedPath + ".br"
	}

	key := cacheKey(compression, requestedPath)

	if app.cache != nil {
		cacheValue, ok := app.cache.Get(key)
		if ok {
			responseItem, ok := cacheValue.(ResponseItem)
			if ok {
				return &responseItem, 0
			} else {
				localRedirectItem := cacheValue.(string)
				return app.getOrCreateResponseItemWithOpener(localRedirectItem, compression, actualContentType, opener)
			}
		}
	}

	dirPath, fileName := filepath.Split(requestedPath)
	file, err := opener(dirPath, fileName)
	if err != nil {
		if app.params.SpaMode && compression == None && requestedPath != rootIndexPath {
			newPath := path.Join(app.params.Directory, "index.html")
			if app.cache != nil {
				app.cache.Add(key, newPath)
			}
			return app.getOrCreateResponseItemWithOpener(newPath, compression, actualContentType, opener)
		}
		return nil, http.StatusNotFound
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		if app.params.SpaMode && compression == None && requestedPath != rootIndexPath {
			newPath := path.Join(app.params.Directory, "index.html")
			if app.cache != nil {
				app.cache.Add(key, newPath)
			}
			return app.getOrCreateResponseItemWithOpener(newPath, compression, actualContentType, opener)
		}
		return nil, http.StatusNotFound
	}

	if stat.IsDir() && requestedPath != rootIndexPath {
		if app.params.SpaMode && compression == None {
			newPath := path.Join(app.params.Directory, "index.html")
			if app.cache != nil {
				app.cache.Add(key, newPath)
			}
			return app.getOrCreateResponseItemWithOpener(newPath, compression, actualContentType, opener)
		} else if !app.params.SpaMode && compression == None {
			newPath := path.Join(requestedPath, "index.html")
			if app.cache != nil {
				app.cache.Add(key, newPath)
			}
			return app.getOrCreateResponseItemWithOpener(newPath, compression, actualContentType, opener)
		}

		return nil, http.StatusNotFound
	}

	content := make([]byte, stat.Size())
	_, err = io.ReadFull(file, content)
	if err != nil {
		return nil, http.StatusInternalServerError
	}

	name := stat.Name()
	var contentType string
	if compression == None {
		contentType = mime.TypeByExtension(filepath.Ext(name))
	} else {
		contentType = *actualContentType
	}

	responseItem := ResponseItem{
		Path:        requestedPath,
		Name:        name,
		ModTime:     stat.ModTime(),
		Content:     content,
		ContentType: contentType,
	}

	if app.cache != nil {
		app.cache.Add(key, responseItem)
	}

	return &responseItem, 0
}

func (app *App) GetFilePath(urlPath string) (string, bool) {
	requestedPath := path.Join(app.params.Directory, urlPath)

	if _, err := os.Stat(requestedPath); !os.IsNotExist(err) {
		requestedPath, err = filepath.EvalSymlinks(requestedPath)
	}

	if !strings.HasPrefix(requestedPath, app.params.Directory) {
		return "", false
	}

	return requestedPath, true
}

func (app *App) mapRequestPath(urlPath string) string {
	basePath := app.params.BasePath
	if basePath == "" || basePath == "/" {
		return urlPath
	}
	if urlPath == basePath || urlPath == basePath+"/" {
		return "/"
	}
	basePathWithSlash := basePath + "/"
	if strings.HasPrefix(urlPath, basePathWithSlash) {
		return strings.TrimPrefix(urlPath, basePath)
	}
	return urlPath
}

func (app *App) HandlerFuncNew(w http.ResponseWriter, r *http.Request) {
	mappedRequestPath := app.mapRequestPath(r.URL.Path)
	requestedPath, valid := app.GetFilePath(mappedRequestPath)

	if !valid {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	responseItem, errorCode := app.GetOrCreateResponseItem(requestedPath, None, nil)
	if errorCode != 0 {
		w.WriteHeader(errorCode)
		return
	}

	if r.Header.Get("Range") != "" || app.ShouldSkipCompression(requestedPath) {
		if responseItem.ContentType != "" {
			w.Header().Set("Content-Type", responseItem.ContentType)
		}
		http.ServeContent(w, r, responseItem.Name, responseItem.ModTime, bytes.NewReader(responseItem.Content))
		return
	}

	if slices.Contains(app.params.IgnoreCacheControlPaths, r.URL.Path) ||
		slices.Contains(app.params.IgnoreCacheControlPaths, mappedRequestPath) ||
		path.Ext(responseItem.Name) == ".html" {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", fmt.Sprintf("max-age=%d", app.params.CacheControlMaxAge))
	}

	var brotliApplicable bool
	var gzipApplicable bool
	var overThreshold = int64(len(responseItem.Content)) > app.params.Threshold

	acceptEncodingHeader := r.Header.Get("Accept-Encoding")
	if app.params.Brotli || app.params.Gzip {
		if strings.Contains(acceptEncodingHeader, "*") {
			brotliApplicable = app.params.Brotli
			gzipApplicable = app.params.Gzip
		} else {
			brotliApplicable = app.params.Brotli && strings.Contains(acceptEncodingHeader, "br")
			gzipApplicable = app.params.Gzip && strings.Contains(acceptEncodingHeader, "gzip")

		}
	}

	if brotliApplicable && overThreshold {
		brotliResponseItem, _ := app.GetOrCreateResponseItem(responseItem.Path, Brotli, &responseItem.ContentType)

		if brotliResponseItem != nil {
			responseItem = brotliResponseItem
			w.Header().Set("Content-Encoding", "br")
		}
	} else if gzipApplicable && overThreshold {
		gzipResponseItem, _ := app.GetOrCreateResponseItem(responseItem.Path, Gzip, &responseItem.ContentType)

		if gzipResponseItem != nil {
			responseItem = gzipResponseItem
			w.Header().Set("Content-Encoding", "gzip")
		}
	}

	if responseItem.ContentType != "" {
		w.Header().Set("Content-Type", responseItem.ContentType)
	}

	http.ServeContent(w, r, responseItem.Name, responseItem.ModTime, bytes.NewReader(responseItem.Content))
}

func (app *App) Listen() {
	var handlerFunc http.Handler = http.HandlerFunc(app.HandlerFuncNew)
	if app.params.BasicAuthEnabled {
		handlerFunc = app.BasicAuthMiddleware(handlerFunc)
		if logger := app.authLogger(); logger != nil {
			realm := app.params.BasicAuthRealm
			if realm == "" {
				realm = defaultBasicAuthRealm
			}
			logger.Info("[AUTH] enabled", "realm", realm)
		}
	}
	if app.params.Logger {
		handlerFunc = util.LogRequestHandler(handlerFunc, &util.LogRequestHandlerOptions{
			Pretty: app.params.LogPretty,
		})
	}

	app.server = &http.Server{
		Addr:    fmt.Sprintf("%s:%d", app.params.Address, app.params.Port),
		Handler: handlerFunc,
	}

	fmt.Printf("Server listening on http://%s\n", app.server.Addr)
	err := app.listenAndServe(app.server)
	if err != nil {
		panic(err)
	}
}
