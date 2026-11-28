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
import android.text.InputType
import android.view.Gravity
import android.view.View
import android.view.inputmethod.EditorInfo
import android.util.AtomicFile
import android.view.WindowManager
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.ArrayAdapter
import android.widget.Button
import android.widget.CheckBox
import android.widget.ImageButton
import android.widget.EditText
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.ScrollView
import android.widget.Spinner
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
        val settingsButton = ImageButton(this).apply {
            setImageResource(android.R.drawable.ic_menu_manage)
            contentDescription = "Pengaturan AI dan wallet"
            setBackgroundResource(android.R.drawable.list_selector_background)
            setOnClickListener { showSettings() }
        }
        serviceStatus = TextView(this).apply { text = "Layanan berhenti"; setPadding(16, 4, 16, 4) }
        val controls = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            addView(Button(context).apply { text = "Mulai layanan"; setOnClickListener { startDeskService(DeskService.ACTION_START) } }, LinearLayout.LayoutParams(0, -2, 1f))
            addView(Button(context).apply { text = "Hentikan"; setOnClickListener { startDeskService(DeskService.ACTION_STOP) } }, LinearLayout.LayoutParams(0, -2, 1f))
            val size = (48 * resources.displayMetrics.density).toInt()
            addView(settingsButton, LinearLayout.LayoutParams(size, size).apply { gravity = Gravity.CENTER_VERTICAL })
        }
        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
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
        val original = try { if (envFile.exists()) envFile.readText() else DEFAULT_ENV } catch (_: Exception) {
            Toast.makeText(this, "Gagal membaca pengaturan", Toast.LENGTH_LONG).show()
            return
        }
        fun existing(key: String) = EnvSettings.value(original, key).orEmpty()
        val body = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            val pad = (20 * resources.displayMetrics.density).toInt()
            setPadding(pad, pad / 2, pad, 0)
        }
        fun label(text: String) { body.addView(TextView(this).apply { this.text = text; setPadding(0, 16, 0, 4) }) }
        fun field(hintText: String, value: String = "", secret: Boolean = false, fieldTag: String): EditText {
            return EditText(this).apply {
                hint = hintText
                tag = fieldTag
                setSingleLine(true)
                if (secret) {
                    inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_PASSWORD
                    isSaveEnabled = false
                    imeOptions = imeOptions or EditorInfo.IME_FLAG_NO_EXTRACT_UI
                    if (Build.VERSION.SDK_INT >= 26) {
                        importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO
                        imeOptions = imeOptions or EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING
                    }
                }
                setText(value)
                body.addView(this)
            }
        }
        fun clearBox(text: String) = CheckBox(this).apply { this.text = text; body.addView(this) }
        fun stored(vararg keys: String): String = if (keys.any { existing(it).isNotBlank() }) "tersimpan — kosongkan untuk mempertahankan" else "belum disimpan"

        label("Layanan AI • opsional dan dapat dikenai biaya")
        val enabled = CheckBox(this).apply {
            text = "Aktifkan saran AI"
            isChecked = existing("DESK_LLM_ENABLED").equals("true", ignoreCase = true)
            body.addView(this)
        }
        val oldProvider = existing("DESK_LLM_PROVIDER").ifBlank { "openai-compatible" }
        val providers = mutableListOf("openai-compatible", "vercel")
        if (oldProvider !in providers) providers.add(oldProvider)
        val provider = Spinner(this).apply {
            adapter = ArrayAdapter(this@MainActivity, android.R.layout.simple_spinner_dropdown_item, providers)
            setSelection(providers.indexOf(oldProvider))
            tag = "ai_provider"
            body.addView(this)
        }
        label("Model AI (Vercel: provider/model)")
        val model = field("openai/gpt-4o-mini", existing("DESK_LLM_MODEL").ifBlank {
            if (oldProvider == "vercel") "openai/gpt-4o-mini" else existing("DESK_GROK_MODEL").ifBlank { "grok-4.7" }
        }, fieldTag = "ai_model")
        label("Base URL untuk OpenAI-compatible (diabaikan Vercel)")
        val baseUrl = field("https://api.x.ai/v1", existing("DESK_LLM_BASE_URL").ifBlank { "https://api.x.ai/v1" }, fieldTag = "ai_base_url")
        label("API key OpenAI-compatible / xAI: ${stored("DESK_LLM_API_KEY", "XAI_API_KEY")}")
        val genericKey = field("Key baru (opsional)", secret = true, fieldTag = "ai_api_key")
        val clearGeneric = clearBox("Hapus key OpenAI-compatible dan XAI_API_KEY lama")
        label("API key Vercel Gateway: ${stored("AI_GATEWAY_API_KEY")}")
        val vercelKey = field("Key baru (opsional)", secret = true, fieldTag = "vercel_api_key")
        val clearVercel = clearBox("Hapus key Vercel")

        label("Wallet Solana • live trading masih terkunci")
        body.addView(TextView(this).apply {
            text = "Live buy/sell dinonaktifkan sampai audit keselamatan selesai. Menyimpan private key tidak mengaktifkan transaksi. Jangan gunakan wallet bernilai."
        })
        val rpc = field("SOLANA_RPC_URL (opsional)", existing("SOLANA_RPC_URL"), fieldTag = "solana_rpc")
        val publicKey = field("SOLANA_PUBLIC_KEY (opsional)", existing("SOLANA_PUBLIC_KEY"), fieldTag = "solana_public_key")
        label("Private key Solana: ${stored("SOLANA_PRIVATE_KEY")}")
        val privateKey = field("Private key baru (opsional)", secret = true, fieldTag = "solana_private_key")
        val clearPrivate = clearBox("Hapus private key")
        body.addView(TextView(this).apply {
            text = "Key tersimpan di penyimpanan privat aplikasi tanpa enkripsi tambahan. Jangan bagikan key atau memasukkannya di chat."
        })
        lateinit var dialog: AlertDialog
        body.addView(Button(this).apply {
            text = "Lanjutan: edit .env mentah"
            setOnClickListener {
                AlertDialog.Builder(this@MainActivity).setTitle("Tampilkan konfigurasi rahasia?")
                    .setMessage("Editor mentah akan menampilkan API key dan private key dalam teks biasa. Perubahan di formulir ini belum disimpan.")
                    .setNegativeButton("Batal", null)
                    .setPositiveButton("Lanjut") { _, _ -> dialog.dismiss(); showRawSettings() }
                    .show()
            }
        })
        val scroll = ScrollView(this).apply { addView(body) }
        dialog = AlertDialog.Builder(this).setTitle("Pengaturan AI dan wallet")
            .setView(scroll).setNegativeButton("Batal", null).setPositiveButton("Simpan", null).create()
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
                val fields = listOf(model, baseUrl, genericKey, vercelKey, rpc, publicKey, privateKey)
                val invalid = fields.firstOrNull { !EnvSettings.validValue(it.text.toString()) }
                if (invalid != null) {
                    invalid.error = "Nilai harus satu baris tanpa ' #'"
                    return@setOnClickListener
                }
                if ((clearGeneric.isChecked && genericKey.text.isNotBlank()) ||
                    (clearVercel.isChecked && vercelKey.text.isNotBlank()) ||
                    (clearPrivate.isChecked && privateKey.text.isNotBlank())) {
                    Toast.makeText(this, "Pilih hapus atau isi key baru, jangan keduanya.", Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                val selectedProvider = provider.selectedItem.toString()
                if (enabled.isChecked && selectedProvider == "vercel" && !model.text.toString().contains('/')) {
                    model.error = "Gunakan format provider/model, misalnya openai/gpt-4o-mini"
                    return@setOnClickListener
                }
                var result = original
                result = EnvSettings.set(result, "DESK_LLM_PROVIDER", selectedProvider)
                result = EnvSettings.set(result, "DESK_LLM_ENABLED", enabled.isChecked.toString())
                result = EnvSettings.set(result, "DESK_LLM_MODEL", model.text.toString().trim())
                result = EnvSettings.set(result, "DESK_LLM_BASE_URL", baseUrl.text.toString().trim())
                result = EnvSettings.set(result, "SOLANA_RPC_URL", rpc.text.toString().trim())
                result = EnvSettings.set(result, "SOLANA_PUBLIC_KEY", publicKey.text.toString().trim())
                fun updateSecret(key: String, value: EditText, clear: CheckBox) {
                    result = when {
                        clear.isChecked -> EnvSettings.remove(result, key)
                        value.text.isNotBlank() -> EnvSettings.set(result, key, value.text.toString().trim())
                        else -> result
                    }
                }
                updateSecret("DESK_LLM_API_KEY", genericKey, clearGeneric)
                if (clearGeneric.isChecked) result = EnvSettings.remove(result, "XAI_API_KEY")
                updateSecret("AI_GATEWAY_API_KEY", vercelKey, clearVercel)
                updateSecret("SOLANA_PRIVATE_KEY", privateKey, clearPrivate)
                if (result.toByteArray(Charsets.UTF_8).size > 65536) {
                    Toast.makeText(this, "Konfigurasi maksimum 64 KB", Toast.LENGTH_LONG).show()
                    return@setOnClickListener
                }
                try {
                    saveSettings(result)
                    dialog.dismiss()
                    applySettings()
                } catch (_: Exception) {
                    Toast.makeText(this, "Gagal menyimpan pengaturan", Toast.LENGTH_LONG).show()
                }
            }
        }
        dialog.show()
    }

    private fun saveSettings(content: String) {
        val atomic = AtomicFile(envFile)
        var output: java.io.FileOutputStream? = null
        try {
            output = atomic.startWrite()
            output.write(content.toByteArray(Charsets.UTF_8))
            atomic.finishWrite(output)
        } catch (e: Exception) {
            if (output != null) atomic.failWrite(output)
            throw e
        }
    }

    private fun applySettings() {
        if (DeskService.preferences(this).getBoolean(DeskService.KEY_ENABLED, false)) {
            displayedUrl = null
            webView.loadUrl("about:blank")
            Toast.makeText(this, "Disimpan. Memulai ulang desk…", Toast.LENGTH_LONG).show()
            startDeskService(DeskService.ACTION_RELOAD)
        } else {
            Toast.makeText(this, "Disimpan. Mulai layanan untuk menerapkan pengaturan.", Toast.LENGTH_LONG).show()
        }
    }

    private fun showRawSettings() {
        val input = EditText(this).apply {
            setHorizontallyScrolling(false)
            minLines = 10
            maxLines = 18
            isSaveEnabled = false
            if (Build.VERSION.SDK_INT >= 26) {
                importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO
                imeOptions = imeOptions or EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING
            }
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
                    text = EnvSettings.set(text, "DESK_LLM_PROVIDER", "vercel")
                    text = EnvSettings.set(text, "DESK_LLM_ENABLED", "true")
                    text = EnvSettings.set(text, "DESK_LLM_MODEL", "openai/gpt-4o-mini")
                    if (EnvSettings.value(text, "AI_GATEWAY_API_KEY") == null) text = EnvSettings.set(text, "AI_GATEWAY_API_KEY", "")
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
                try {
                    saveSettings(content)
                    dialog.dismiss()
                    applySettings()
                } catch (_: Exception) {
                    input.error = "Gagal menyimpan pengaturan"
                }
            }
        }
        dialog.show()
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
