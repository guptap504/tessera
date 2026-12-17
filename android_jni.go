//go:build (android && cgo) || jnitest

package main

/*
#include <stdlib.h>

#ifdef __ANDROID__
#include <jni.h>

static const char* tessera_jstring_to_c(JNIEnv* env, jstring s) {
	if (s == NULL) return NULL;
	return (*env)->GetStringUTFChars(env, s, NULL);
}

static void tessera_release_jstring(JNIEnv* env, jstring s, const char* cstr) {
	if (s != NULL && cstr != NULL) {
		(*env)->ReleaseStringUTFChars(env, s, cstr);
	}
}

static jstring tessera_c_to_jstring(JNIEnv* env, const char* cstr) {
	if (cstr == NULL) cstr = "";
	return (*env)->NewStringUTF(env, cstr);
}

#else
// Host C-shared compile-verification shims when building with -tags jnitest outside Android NDK
struct _JNIEnvStub;
struct _jobjectStub;
typedef const struct _JNIEnvStub* JNIEnv;
typedef struct _jobjectStub* jclass;
typedef struct _jobjectStub* jstring;
typedef int jint;
#define JNIEXPORT __attribute__((visibility("default")))
#define JNICALL

static const char* tessera_jstring_to_c(JNIEnv* env, jstring s) {
	(void)env;
	return (const char*)s;
}

static void tessera_release_jstring(JNIEnv* env, jstring s, const char* cstr) {
	(void)env;
	(void)s;
	(void)cstr;
}

static jstring tessera_c_to_jstring(JNIEnv* env, const char* cstr) {
	(void)env;
	return (jstring)cstr;
}
#endif
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"tessera/internal/crypto"
	"tessera/internal/gdrive"
	"tessera/internal/server"
	"tessera/internal/store"
)

var (
	androidMu         sync.Mutex
	androidSrvHandler *server.Server
	androidHTTPServer *http.Server
	androidActivePort int
	androidLastErr    string
)

func goStringFromJString(env *C.JNIEnv, js C.jstring) string {
	cstr := C.tessera_jstring_to_c(env, js)
	if cstr == nil {
		return ""
	}
	defer C.tessera_release_jstring(env, js, cstr)
	return C.GoString(cstr)
}

func jStringFromGo(env *C.JNIEnv, s string) C.jstring {
	cs := C.CString(s)
	defer C.free(unsafe.Pointer(cs))
	return C.tessera_c_to_jstring(env, cs)
}

func startEmbeddedAndroidServer(dataDir string) (int, error) {
	androidMu.Lock()
	defer androidMu.Unlock()

	if androidActivePort > 0 && androidHTTPServer != nil {
		return androidActivePort, nil
	}

	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return 0, errors.New("Android app data directory is empty")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return 0, fmt.Errorf("create Android data directory: %w", err)
	}

	// 1. Point Go's os.TempDir() and pure-Go SQLite's temp directory inside the app's private sandbox
	// BEFORE opening any SQLite connection (Android SELinux blocks untrusted_app from /data/local/tmp).
	tmpDir := filepath.Join(dataDir, "tmp")
	_ = os.RemoveAll(tmpDir)
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return 0, fmt.Errorf("create Android temp directory: %w", err)
	}
	_ = os.Setenv("TMPDIR", tmpDir)
	_ = os.Setenv("SQLITE_TMPDIR", tmpDir)
	_ = store.SetTempDirectory(tmpDir)

	// 2. Include Android 14+ Mainline Conscrypt root CA store alongside legacy system CA directories
	// so Go's crypto/x509 verifies Google OAuth/Drive and GitHub Releases TLS certificates on Android 8–16+.
	if strings.TrimSpace(os.Getenv("SSL_CERT_DIR")) == "" {
		_ = os.Setenv(
			"SSL_CERT_DIR",
			"/apex/com.android.conscrypt/cacerts:/system/etc/security/cacerts:/data/misc/keychain/certs-added",
		)
	}

	// Prefer 127.0.0.1:8480 so standard http://localhost:8480/api/oauth/google/callback OAuth redirect URIs
	// work identically to desktop builds; fall back to an ephemeral loopback port only if 8480 is occupied.
	ln, err := net.Listen("tcp", "127.0.0.1:8480")
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, fmt.Errorf("bind local loopback listener: %w", err)
		}
	}

	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return 0, errors.New("resolve bound TCP loopback port failed")
	}
	port := tcpAddr.Port
	listenAddr := fmt.Sprintf("127.0.0.1:%d", port)

	vault, err := crypto.LoadOrCreateVault(
		filepath.Join(dataDir, "master.key"),
		os.Getenv("TESSERA_MASTER_KEY"),
	)
	if err != nil {
		_ = ln.Close()
		return 0, fmt.Errorf("initialize local AES-256-GCM vault: %w", err)
	}

	staticAssets, err := frontendFS()
	if err != nil {
		_ = ln.Close()
		return 0, fmt.Errorf("load embedded Svelte assets: %w", err)
	}

	builtinClientID := firstNonEmpty(os.Getenv("OAUTH_CLIENT_ID"), buildOAuthClientID)
	builtinClientSecret := firstNonEmpty(os.Getenv("OAUTH_CLIENT_SECRET"), buildOAuthClientSecret)

	srvHandler := server.New(nil, vault, gdrive.NewClient(), server.Config{
		DataDir:                  dataDir,
		AndroidLoopbackBridge:    true,
		ListenAddr:               listenAddr,
		MaxUploadBytes:           15 * 1024 * 1024 * 1024,
		SessionTTL:               30 * 24 * time.Hour,
		StaticFS:                 staticAssets,
		BuiltinOAuthClientID:     builtinClientID,
		BuiltinOAuthClientSecret: builtinClientSecret,
		AppVersion:               buildVersion,
		UpdaterGOOS:              "android",
		UpdaterGOARCH:            runtime.GOARCH,
	})

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	androidSrvHandler = srvHandler
	androidHTTPServer = httpSrv
	androidActivePort = port
	androidLastErr = ""

	go func() {
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			androidMu.Lock()
			androidLastErr = serveErr.Error()
			androidActivePort = 0
			androidHTTPServer = nil
			androidMu.Unlock()
		}
	}()

	return port, nil
}

//export Java_io_tessera_drive_TesseraBridge_startServer
func Java_io_tessera_drive_TesseraBridge_startServer(env *C.JNIEnv, clazz C.jclass, jDataDir C.jstring) C.jint {
	_ = clazz
	dataDir := goStringFromJString(env, jDataDir)
	port, err := startEmbeddedAndroidServer(dataDir)
	if err != nil {
		androidMu.Lock()
		androidLastErr = err.Error()
		androidMu.Unlock()
		return -1
	}
	return C.jint(port)
}

//export Java_io_tessera_drive_TesseraBridge_stopServer
func Java_io_tessera_drive_TesseraBridge_stopServer(env *C.JNIEnv, clazz C.jclass) {
	_ = env
	_ = clazz
	androidMu.Lock()
	httpSrv := androidHTTPServer
	srvHandler := androidSrvHandler
	androidHTTPServer = nil
	androidSrvHandler = nil
	androidActivePort = 0
	androidMu.Unlock()

	if srvHandler != nil {
		srvHandler.Close()
	}
	if httpSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(ctx)
		cancel()
	}
}

//export Java_io_tessera_drive_TesseraBridge_lastError
func Java_io_tessera_drive_TesseraBridge_lastError(env *C.JNIEnv, clazz C.jclass) C.jstring {
	_ = clazz
	androidMu.Lock()
	msg := androidLastErr
	androidMu.Unlock()
	return jStringFromGo(env, msg)
}

//export Java_io_tessera_drive_TesseraBridge_downloadVerifiedApkUpdate
func Java_io_tessera_drive_TesseraBridge_downloadVerifiedApkUpdate(env *C.JNIEnv, clazz C.jclass, jDestPath C.jstring) C.jstring {
	_ = clazz
	destPath := goStringFromJString(env, jDestPath)
	androidMu.Lock()
	srvHandler := androidSrvHandler
	androidMu.Unlock()

	if srvHandler == nil {
		return jStringFromGo(env, "Tessera local server is not running")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if _, err := srvHandler.DownloadVerifiedAPKUpdate(ctx, destPath); err != nil {
		return jStringFromGo(env, err.Error())
	}
	return jStringFromGo(env, "")
}
