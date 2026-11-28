package com.slrev.grokdesk

import android.annotation.SuppressLint
import android.app.AlertDialog
import android.Manifest
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.ServiceConnection
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.os.IBinder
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
import androidx.core.content.ContextCompat
import java.io.File

class MainActivity : AppCompatActivity() {
    private lateinit var webView: WebView
    private val envFile by lazy { File(filesDir, ".env") }
    private lateinit var serviceStatus: TextView
    private var binder: DeskService.LocalBinder? = null
    private var bound = false
    private var displayedUrl: String? = null
    private val statusListener: (DeskService.Status) -> Unit = { status ->
        serviceStatus.text = status.message
        if (status.url != null && status.url != displayedUrl) {
            displayedUrl = status.url
            webView.loadUrl(status.url)
        } else if (!status.enabled && displayedUrl != null) {
            displayedUrl = null
            webView.loadUrl("about:blank")
        }
    }
    private val connection = object : ServiceConnection {
        override fun onServiceConnected(name: ComponentName?, service: IBinder?) {
            binder = service as? DeskService.LocalBinder
            binder?.addListener(statusListener)
        }
        override fun onServiceDisconnected(name: ComponentName?) { binder = null; serviceStatus.text = "Layanan terputus" }
    }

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
        serviceStatus = TextView(this).apply { text = "Layanan berhenti"; setPadding(16, 4, 16, 4) }
        val controls = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(Button(context).apply { text = "Mulai layanan"; setOnClickListener { startDeskService(DeskService.ACTION_START) } }, LinearLayout.LayoutParams(0, -2, 1f))
            addView(Button(context).apply { text = "Hentikan"; setOnClickListener { startDeskService(DeskService.ACTION_STOP) } }, LinearLayout.LayoutParams(0, -2, 1f))
        }
        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(settingsButton)
            addView(controls)
            addView(serviceStatus)
            addView(webView, LinearLayout.LayoutParams(-1, 0, 1f))
        }
        setContentView(layout)
        if (Build.VERSION.SDK_INT >= 33 && ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        }
    }

    private fun startDeskService(action: String) {
        try {
            val intent = Intent(this, DeskService::class.java).setAction(action)
            if (action == DeskService.ACTION_STOP) startService(intent)
            else ContextCompat.startForegroundService(this, intent)
        } catch (_: RuntimeException) {
            Toast.makeText(this, "Android menolak memulai layanan. Buka aplikasi dan coba lagi.", Toast.LENGTH_LONG).show()
        }
    }

    override fun onStart() {
        super.onStart()
        bound = bindService(Intent(this, DeskService::class.java), connection, Context.BIND_AUTO_CREATE)
    }

    override fun onStop() {
        if (bound) { binder?.removeListener(statusListener); unbindService(connection); binder = null; bound = false }
        super.onStop()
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
            addView(Button(context).apply {
                text = "Pakai Vercel AI Gateway"
                setOnClickListener {
                    // Only the selected settings are replaced; existing keys and other options remain intact.
                    var text = input.text.toString()
                    text = setEnvValue(text, "DESK_LLM_PROVIDER", "vercel")
                    text = setEnvValue(text, "DESK_LLM_ENABLED", "true")
                    text = setEnvValue(text, "DESK_LLM_MODEL", "openai/gpt-4o-mini")
                    if (!hasEnvKey(text, "AI_GATEWAY_API_KEY")) text = setEnvValue(text, "AI_GATEWAY_API_KEY", "")
                    input.setText(text)
                    Toast.makeText(this@MainActivity, "Isi AI_GATEWAY_API_KEY, lalu simpan. Model dapat diubah.", Toast.LENGTH_LONG).show()
                }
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
                    if (DeskService.preferences(this).getBoolean(DeskService.KEY_ENABLED, false)) {
                        displayedUrl = null
                        webView.loadUrl("about:blank")
                        Toast.makeText(this, "Disimpan. Memulai ulang desk…", Toast.LENGTH_LONG).show()
                        startDeskService(DeskService.ACTION_RELOAD)
                    } else {
                        Toast.makeText(this, "Disimpan. Mulai layanan untuk menerapkan pengaturan.", Toast.LENGTH_LONG).show()
                    }
                } catch (e: Exception) {
                    if (output != null) atomic.failWrite(output)
                    input.error = "Gagal menyimpan pengaturan"
                }
            }
        }
        dialog.show()
    }

    private fun hasEnvKey(text: String, key: String): Boolean = text.lineSequence().any {
        val line = it.trim().removePrefix("export ").trimStart()
        !line.startsWith("#") && line.substringBefore('=', "").trim() == key
    }

    private fun setEnvValue(text: String, key: String, value: String): String {
        val lines = text.lines().filterNot {
            val line = it.trim().removePrefix("export ").trimStart()
            !line.startsWith("#") && line.substringBefore('=', "").trim() == key
        }.toMutableList()
        while (lines.isNotEmpty() && lines.last().isEmpty()) lines.removeAt(lines.lastIndex)
        lines.add("$key=$value")
        return lines.joinToString("\n", postfix = "\n")
    }

    override fun onDestroy() {
        webView.destroy()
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
# Vercel preset: DESK_LLM_PROVIDER=vercel and AI_GATEWAY_API_KEY=...
# OpenAI example: https://api.openai.com/v1 and gpt-4o-mini
# SOLANA_RPC_URL=
# SOLANA_PUBLIC_KEY=
"""
    }
}
