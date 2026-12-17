package io.tessera.drive

import android.annotation.SuppressLint
import android.app.Activity
import android.content.ContentValues
import android.content.Intent
import android.graphics.Color
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Environment
import android.provider.MediaStore
import android.provider.Settings
import android.view.Gravity
import android.view.ViewGroup
import android.webkit.CookieManager
import android.webkit.JavascriptInterface
import android.webkit.URLUtil
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.FrameLayout
import android.widget.TextView
import android.widget.Toast
import androidx.activity.ComponentActivity
import androidx.activity.OnBackPressedCallback
import androidx.activity.result.contract.ActivityResultContracts
import androidx.browser.customtabs.CustomTabsIntent
import androidx.core.content.FileProvider
import androidx.core.view.ViewCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.view.WindowInsetsControllerCompat
import org.json.JSONObject
import java.io.File
import java.io.FileOutputStream
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

class MainActivity : ComponentActivity() {

    private var webView: WebView? = null
    private var serverPort: Int = -1
    private var pendingFileCallback: ValueCallback<Array<Uri>>? = null
    private var resumeUpdateAfterPermission = false
    private val apkUpdateInFlight = AtomicBoolean(false)
    private val ioExecutor = Executors.newCachedThreadPool()

    private val fileChooserLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult()
    ) { result ->
        val callback = pendingFileCallback
        pendingFileCallback = null
        if (callback == null) return@registerForActivityResult

        if (result.resultCode != Activity.RESULT_OK || result.data == null) {
            callback.onReceiveValue(null)
            return@registerForActivityResult
        }

        val data = result.data!!
        val uris = mutableListOf<Uri>()
        val clip = data.clipData
        if (clip != null && clip.itemCount > 0) {
            for (i in 0 until clip.itemCount) {
                clip.getItemAt(i)?.uri?.let { uris.add(it) }
            }
        } else {
            data.data?.let { uris.add(it) }
        }
        callback.onReceiveValue(if (uris.isEmpty()) null else uris.toTypedArray())
    }

    private val installPermissionLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult()
    ) {
        if (resumeUpdateAfterPermission) {
            resumeUpdateAfterPermission = false
            if (packageManager.canRequestPackageInstalls()) {
                startVerifiedApkDownloadAndInstall()
            } else {
                notifyJsApkUpdateResult(
                    false,
                    "Allow 'Install unknown apps' for Tessera in Android Settings to install updates."
                )
            }
        }
    }

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        val dataDir = File(filesDir, "data").apply { mkdirs() }
        serverPort = TesseraBridge.startServer(dataDir.absolutePath)
        if (serverPort <= 0) {
            val errText = TesseraBridge.lastError().ifEmpty { "Unknown Go server initialization error" }
            setContentView(buildStartupErrorView(errText))
            return
        }

        val wv = WebView(this).apply {
            layoutParams = FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT
            )
            setBackgroundColor(Color.parseColor("#0E110F"))
        }

        val cookieMgr = CookieManager.getInstance()
        cookieMgr.setAcceptCookie(true)
        cookieMgr.setAcceptThirdPartyCookies(wv, false)

        val appVer = try {
            packageManager.getPackageInfo(packageName, 0).versionName ?: "1.0"
        } catch (_: Exception) {
            "1.0"
        }

        wv.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = false
            allowContentAccess = true
            mediaPlaybackRequiresUserGesture = false
            setSupportMultipleWindows(false)
            userAgentString = "$userAgentString TesseraAndroid/$appVer"
        }

        wv.addJavascriptInterface(AndroidJsBridge(), "TesseraAndroid")

        wv.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(view: WebView, request: WebResourceRequest): Boolean {
                return routeNavigationUri(request.url)
            }

            override fun onPageFinished(view: WebView?, url: String?) {
                super.onPageFinished(view, url)
                CookieManager.getInstance().flush()
            }
        }

        wv.webChromeClient = object : WebChromeClient() {
            override fun onShowFileChooser(
                webView: WebView?,
                filePathCallback: ValueCallback<Array<Uri>>?,
                fileChooserParams: FileChooserParams?
            ): Boolean {
                pendingFileCallback?.onReceiveValue(null)
                pendingFileCallback = filePathCallback

                val allowMultiple = fileChooserParams?.mode == FileChooserParams.MODE_OPEN_MULTIPLE
                val pickerIntent = Intent(Intent.ACTION_GET_CONTENT).apply {
                    addCategory(Intent.CATEGORY_OPENABLE)
                    type = "*/*"
                    putExtra(Intent.EXTRA_ALLOW_MULTIPLE, allowMultiple)
                }
                return try {
                    fileChooserLauncher.launch(Intent.createChooser(pickerIntent, "Choose files to upload"))
                    true
                } catch (_: Exception) {
                    pendingFileCallback = null
                    filePathCallback?.onReceiveValue(null)
                    false
                }
            }
        }

        wv.setDownloadListener { url, userAgent, contentDisposition, mimeType, _ ->
            val cookieHeader = CookieManager.getInstance().getCookie(url).orEmpty()
            val fileName = URLUtil.guessFileName(url, contentDisposition, mimeType)
            downloadFromLoopbackToDownloads(url, userAgent, cookieHeader, mimeType, fileName)
        }

        webView = wv
        val rootContainer = FrameLayout(this).apply {
            layoutParams = ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT
            )
            setBackgroundColor(Color.parseColor("#151917"))
            addView(wv)
        }

        // Respect Android 15+ (targetSdk 35) mandatory edge-to-edge system bars, camera cutouts, and IME keyboard insets
        WindowInsetsControllerCompat(window, rootContainer).apply {
            isAppearanceLightStatusBars = false
            isAppearanceLightNavigationBars = false
        }
        ViewCompat.setOnApplyWindowInsetsListener(rootContainer) { view, windowInsets ->
            val insets = windowInsets.getInsets(
                WindowInsetsCompat.Type.systemBars() or
                    WindowInsetsCompat.Type.displayCutout() or
                    WindowInsetsCompat.Type.ime()
            )
            view.setPadding(insets.left, insets.top, insets.right, insets.bottom)
            WindowInsetsCompat.CONSUMED
        }

        setContentView(rootContainer)

        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() {
                val activeWebView = webView
                if (activeWebView != null && activeWebView.canGoBack()) {
                    activeWebView.goBack()
                } else {
                    isEnabled = false
                    onBackPressedDispatcher.onBackPressed()
                }
            }
        })

        val initialUri = intent?.data
        if (initialUri != null && isOAuthCallbackDeepLink(initialUri)) {
            deliverOAuthCallbackToWebView(initialUri)
        } else {
            wv.loadUrl(localBaseUrl())
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        val uri = intent.data ?: return
        if (isOAuthCallbackDeepLink(uri)) {
            deliverOAuthCallbackToWebView(uri)
        }
    }

    override fun onPause() {
        CookieManager.getInstance().flush()
        super.onPause()
    }

    override fun onDestroy() {
        pendingFileCallback?.onReceiveValue(null)
        pendingFileCallback = null
        webView?.destroy()
        webView = null
        if (isFinishing) {
            ioExecutor.shutdown()
            TesseraBridge.stopServer()
        }
        super.onDestroy()
    }

    private fun localBaseUrl(): String = "http://localhost:$serverPort"

    private fun isLocalServerUri(uri: Uri): Boolean {
        val scheme = uri.scheme?.lowercase() ?: return false
        val host = uri.host?.lowercase() ?: return false
        return scheme == "http" && (host == "localhost" || host == "127.0.0.1") && uri.port == serverPort
    }

    private fun isOAuthCallbackDeepLink(uri: Uri): Boolean {
        return uri.scheme?.lowercase() == "tessera" && uri.host?.lowercase() == "oauth-callback"
    }

    private fun deliverOAuthCallbackToWebView(uri: Uri) {
        val wv = webView ?: return
        val query = uri.encodedQuery.orEmpty()
        val target = if (query.isNotEmpty()) {
            "${localBaseUrl()}/api/oauth/google/callback?$query"
        } else {
            "${localBaseUrl()}/api/oauth/google/callback"
        }
        wv.stopLoading()
        wv.loadUrl(target)
    }

    private fun routeNavigationUri(uri: Uri): Boolean {
        if (isOAuthCallbackDeepLink(uri)) {
            deliverOAuthCallbackToWebView(uri)
            return true
        }
        if (isLocalServerUri(uri)) {
            return false
        }

        val host = uri.host?.lowercase().orEmpty()
        if (host == "accounts.google.com" || host.endsWith(".google.com") && uri.path?.contains("/oauth") == true) {
            openInChromeCustomTab(uri)
            return true
        }

        val scheme = uri.scheme?.lowercase().orEmpty()
        if (scheme == "http" || scheme == "https") {
            openExternalUri(uri)
            return true
        }
        return true
    }

    private fun openInChromeCustomTab(uri: Uri) {
        try {
            val customTabs = CustomTabsIntent.Builder()
                .setShowTitle(true)
                .build()
            customTabs.launchUrl(this, uri)
        } catch (_: Exception) {
            openExternalUri(uri)
        }
    }

    private fun openExternalUri(uri: Uri) {
        try {
            startActivity(Intent(Intent.ACTION_VIEW, uri))
        } catch (_: Exception) {
            Toast.makeText(this, "No app found to open link", Toast.LENGTH_SHORT).show()
        }
    }

    private fun downloadFromLoopbackToDownloads(
        url: String,
        userAgent: String,
        cookieHeader: String,
        mimeType: String?,
        fileName: String
    ) {
        val safeMime = mimeType?.takeIf { it.isNotBlank() } ?: "application/octet-stream"
        val safeName = fileName.ifBlank { "tessera-download" }
        Toast.makeText(this, "Saving $safeName…", Toast.LENGTH_SHORT).show()

        ioExecutor.execute {
            try {
                val conn = (URL(url).openConnection() as HttpURLConnection).apply {
                    requestMethod = "GET"
                    connectTimeout = 15_000
                    readTimeout = 0
                    if (userAgent.isNotBlank()) setRequestProperty("User-Agent", userAgent)
                    if (cookieHeader.isNotBlank()) setRequestProperty("Cookie", cookieHeader)
                }
                conn.connect()
                if (conn.responseCode !in 200..299) {
                    val code = conn.responseCode
                    conn.disconnect()
                    runOnUiThread {
                        Toast.makeText(this, "Download failed (HTTP $code)", Toast.LENGTH_LONG).show()
                    }
                    return@execute
                }

                conn.inputStream.use { input ->
                    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                        val values = ContentValues().apply {
                            put(MediaStore.Downloads.DISPLAY_NAME, safeName)
                            put(MediaStore.Downloads.MIME_TYPE, safeMime)
                            put(MediaStore.Downloads.RELATIVE_PATH, Environment.DIRECTORY_DOWNLOADS)
                            put(MediaStore.Downloads.IS_PENDING, 1)
                        }
                        val resolver = contentResolver
                        val itemUri = resolver.insert(MediaStore.Downloads.EXTERNAL_CONTENT_URI, values)
                            ?: throw IllegalStateException("Could not create file in Downloads")
                        resolver.openOutputStream(itemUri)?.use { out ->
                            input.copyTo(out)
                        }
                        values.clear()
                        values.put(MediaStore.Downloads.IS_PENDING, 0)
                        resolver.update(itemUri, values, null, null)
                    } else {
                        @Suppress("DEPRECATION")
                        val dlDir = Environment.getExternalStoragePublicDirectory(Environment.DIRECTORY_DOWNLOADS)
                        dlDir.mkdirs()
                        val outFile = File(dlDir, safeName)
                        FileOutputStream(outFile).use { out ->
                            input.copyTo(out)
                        }
                    }
                }
                conn.disconnect()

                runOnUiThread {
                    Toast.makeText(this, "Saved $safeName to Downloads", Toast.LENGTH_LONG).show()
                }
            } catch (e: Exception) {
                runOnUiThread {
                    Toast.makeText(this, "Download failed: ${e.message}", Toast.LENGTH_LONG).show()
                }
            }
        }
    }

    private fun startVerifiedApkDownloadAndInstall() {
        if (!packageManager.canRequestPackageInstalls()) {
            resumeUpdateAfterPermission = true
            Toast.makeText(
                this,
                "Allow Tessera to install app updates, then return back",
                Toast.LENGTH_LONG
            ).show()
            val permIntent = Intent(
                Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                Uri.parse("package:$packageName")
            )
            installPermissionLauncher.launch(permIntent)
            return
        }

        if (!apkUpdateInFlight.compareAndSet(false, true)) {
            return
        }

        ioExecutor.execute {
            try {
                val updatesDir = File(cacheDir, "updates").apply { mkdirs() }
                val targetApk = File(updatesDir, "tessera-update.apk")
                val err = TesseraBridge.downloadVerifiedApkUpdate(targetApk.absolutePath)
                if (err.isNotEmpty()) {
                    notifyJsApkUpdateResult(false, err)
                    return@execute
                }

                val apkUri = FileProvider.getUriForFile(
                    this,
                    "$packageName.fileprovider",
                    targetApk
                )
                val installIntent = Intent(Intent.ACTION_VIEW).apply {
                    setDataAndType(apkUri, "application/vnd.android.package-archive")
                    addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                }
                notifyJsApkUpdateResult(true, "Verified SHA-256 checksum — opening Android system updater…")
                runOnUiThread {
                    startActivity(installIntent)
                }
            } catch (e: Exception) {
                notifyJsApkUpdateResult(false, e.message ?: "Failed to launch Android updater")
            } finally {
                apkUpdateInFlight.set(false)
            }
        }
    }

    private fun notifyJsApkUpdateResult(ok: Boolean, message: String) {
        runOnUiThread {
            val wv = webView ?: return@runOnUiThread
            val quoted = JSONObject.quote(message)
            wv.evaluateJavascript(
                "window.__tesseraOnApkUpdateResult && window.__tesseraOnApkUpdateResult($ok, $quoted);",
                null
            )
        }
    }

    private fun buildStartupErrorView(errMsg: String): TextView {
        return TextView(this).apply {
            text = "Tessera failed to start local engine:\n\n$errMsg"
            setTextColor(Color.parseColor("#F2EDE2"))
            setBackgroundColor(Color.parseColor("#0E110F"))
            textSize = 15f
            gravity = Gravity.CENTER
            setPadding(64, 64, 64, 64)
        }
    }

    inner class AndroidJsBridge {
        @JavascriptInterface
        fun isAndroidApp(): Boolean = true

        @JavascriptInterface
        fun triggerApkUpdate() {
            runOnUiThread {
                val currentUrl = webView?.url ?: return@runOnUiThread
                val uri = Uri.parse(currentUrl)
                if (!isLocalServerUri(uri)) {
                    return@runOnUiThread
                }
                startVerifiedApkDownloadAndInstall()
            }
        }
    }
}
