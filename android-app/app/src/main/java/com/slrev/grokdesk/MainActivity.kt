package com.slrev.grokdesk

import android.annotation.SuppressLint
import android.os.Bundle
import android.webkit.WebChromeClient
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import desk.Desk
import java.io.File

class MainActivity : AppCompatActivity() {

    private lateinit var webView: WebView

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        webView = WebView(this)
        setContentView(webView)

        webView.settings.apply {
            javaScriptEnabled = true
            domStorageEnabled = true
            allowFileAccess = true
        }
        webView.webViewClient = WebViewClient()
        webView.webChromeClient = WebChromeClient()

        // Data dir & external .env in Android app external files dir:
        // /sdcard/Android/data/com.slrev.grokdesk/files/.env
        val extDir = getExternalFilesDir(null) ?: filesDir
        val dataDir = File(extDir, "data").apply { mkdirs() }
        val envFile = File(extDir, ".env")
        val envPath = if (envFile.exists()) envFile.absolutePath else ""

        try {
            val url = Desk.startDesk("127.0.0.1", 8789, "live", dataDir.absolutePath, envPath)
            if (url.isNotEmpty()) {
                webView.loadUrl(url)
            }
        } catch (e: Exception) {
            Toast.makeText(this, "Error start desk: ${e.message}", Toast.LENGTH_LONG).show()
        }
    }

    override fun onDestroy() {
        super.onDestroy()
        try {
            Desk.stopDesk()
        } catch (_: Exception) {
        }
    }
}
