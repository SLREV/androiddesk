package com.slrev.grokdesk

import android.annotation.SuppressLint
import android.app.AlertDialog
import android.os.Bundle
import android.util.AtomicFile
import android.view.WindowManager
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Button
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import desk.Desk
import java.io.File
import java.util.concurrent.Executors

class MainActivity : AppCompatActivity() {
    private lateinit var webView: WebView
    private val worker = Executors.newSingleThreadExecutor()
    private val envFile by lazy { File(filesDir, ".env") }
    private val dataDir by lazy { File(filesDir, "data").apply { mkdirs() } }
    @Volatile private var destroyed = false

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // Configuration may contain API keys. Do not allow screenshots or backups.
        window.setFlags(WindowManager.LayoutParams.FLAG_SECURE, WindowManager.LayoutParams.FLAG_SECURE)
        val legacy = getExternalFilesDir(null)?.let { File(it, ".env") }
        if (!envFile.exists() && legacy?.exists() == true) {
            try {
                envFile.writeBytes(legacy.readBytes())
                Toast.makeText(this, "Konfigurasi lama disalin ke penyimpanan privat. Hapus salinan .env eksternal secara manual.", Toast.LENGTH_LONG).show()
            } catch (e: Exception) {
                Toast.makeText(this, "Gagal menyalin konfigurasi lama", Toast.LENGTH_LONG).show()
            }
        }
        webView = WebView(this).apply {
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.allowFileAccess = false
            webViewClient = object : WebViewClient() {
                override fun shouldOverrideUrlLoading(view: WebView?, request: android.webkit.WebResourceRequest?): Boolean {
                    val uri = request?.url ?: return true
                    return uri.scheme != "http" || uri.host != "127.0.0.1"
                }
            }
        }
        val settingsButton = Button(this).apply {
            text = "Pengaturan .env / AI"
            setOnClickListener { showSettings() }
        }
        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(settingsButton)
            addView(webView, LinearLayout.LayoutParams(-1, 0, 1f))
        }
        setContentView(layout)
        startDesk()
    }

    private fun startDesk() { worker.execute { startDeskOnWorker() } }

    private fun startDeskOnWorker() {
        if (destroyed) return
        try {
            val url = Desk.startDesk("127.0.0.1", 8789, "", dataDir.absolutePath, envFile.absolutePath)
            runOnUiThread { if (!destroyed && url.isNotEmpty()) webView.loadUrl(url) }
        } catch (e: Exception) {
            runOnUiThread { if (!destroyed) Toast.makeText(this, "Gagal memulai desk: ${e.message}", Toast.LENGTH_LONG).show() }
        }
    }

    private fun showSettings() {
        val input = EditText(this).apply {
            setHorizontallyScrolling(false)
            minLines = 10
            maxLines = 18
            setText(if (envFile.exists()) envFile.readText() else DEFAULT_ENV)
        }
        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(24, 8, 24, 0)
            addView(TextView(context).apply {
                text = "Satu KEY=VALUE per baris. Kunci disimpan privat tanpa enkripsi tambahan. AI opsional dapat berbayar dan hanya memberi saran. Live trading dinonaktifkan."
            })
            addView(input)
        }
        val dialog = AlertDialog.Builder(this).setTitle("Pengaturan .env / LLM")
            .setView(layout).setNegativeButton("Batal", null)
            .setPositiveButton("Simpan & mulai ulang", null).create()
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
                val content = input.text.toString()
                if (content.toByteArray(Charsets.UTF_8).size > 65536) {
                    input.error = "Maksimum 64 KB"
                    return@setOnClickListener
                }
                val atomic = AtomicFile(envFile)
                var output: java.io.FileOutputStream? = null
                try {
                    output = atomic.startWrite()
                    output.write(content.toByteArray(Charsets.UTF_8))
                    atomic.finishWrite(output)
                    dialog.dismiss()
                    webView.loadUrl("about:blank")
                    Toast.makeText(this, "Disimpan. Memulai ulang desk…", Toast.LENGTH_LONG).show()
                    worker.execute {
                        try { Desk.stopDesk() } catch (_: Exception) { }
                        startDeskOnWorker()
                    }
                } catch (e: Exception) {
                    if (output != null) atomic.failWrite(output)
                    input.error = "Gagal menyimpan pengaturan"
                }
            }
        }
        dialog.show()
    }

    override fun onDestroy() {
        destroyed = true
        webView.destroy()
        worker.execute { try { Desk.stopDesk() } catch (_: Exception) { } }
        worker.shutdown()
        super.onDestroy()
    }

    companion object {
        private const val DEFAULT_ENV = """# Paper trading; live execution is disabled.
DESK_MODE=demo
DESK_EXECUTION_MODE=paper
DESK_INTERVAL_SEC=30

# Optional paid AI advice. OpenAI-compatible HTTPS providers only.
DESK_LLM_ENABLED=false
DESK_LLM_BASE_URL=https://api.x.ai/v1
DESK_LLM_MODEL=grok-4.7
DESK_LLM_API_KEY=
# OpenAI example: https://api.openai.com/v1 and gpt-4o-mini
# SOLANA_RPC_URL=
# SOLANA_PUBLIC_KEY=
"""
    }
}
