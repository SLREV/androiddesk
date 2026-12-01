package com.slrev.grokdesk

import android.Manifest
import android.annotation.SuppressLint
import android.app.AlertDialog
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.ServiceConnection
import android.content.pm.PackageManager
import android.graphics.Color
import android.graphics.Typeface
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.IBinder
import android.text.InputType
import android.text.TextUtils
import android.util.AtomicFile
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.view.WindowManager
import android.view.inputmethod.EditorInfo
import android.webkit.JavascriptInterface
import android.webkit.JsResult
import android.webkit.WebChromeClient
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.AdapterView
import android.widget.ArrayAdapter
import android.widget.Button
import android.widget.CheckBox
import android.widget.EditText
import android.widget.ImageButton
import android.widget.LinearLayout
import android.widget.ScrollView
import android.widget.Spinner
import android.widget.TextView
import android.widget.Toast
import androidx.appcompat.app.AppCompatActivity
import androidx.appcompat.widget.TooltipCompat
import androidx.core.content.ContextCompat
import java.io.ByteArrayInputStream
import java.io.File
import java.io.FileOutputStream

class MainActivity : AppCompatActivity() {
    private lateinit var webView: WebView
    private val envFile by lazy { File(filesDir, ".env") }
    private lateinit var serviceStatus: TextView
    private var binder: DeskService.LocalBinder? = null
    private var bound = false
    private var displayedUrl: String? = null
    private var displayedPort: Int = -1

    private val statusListener: (DeskService.Status) -> Unit = { status ->
        serviceStatus.text = status.message
        if (status.url != null && status.url != displayedUrl) {
            val parsedPort = runCatching { Uri.parse(status.url).port }.getOrDefault(-1)
            displayedPort = parsedPort
            displayedUrl = status.url
            webView.loadUrl(status.url)
        } else if (!status.enabled && displayedUrl != null) {
            displayedUrl = null
            displayedPort = -1
            webView.loadUrl("about:blank")
        }
    }

    private val connection = object : ServiceConnection {
        override fun onServiceConnected(name: ComponentName?, service: IBinder?) {
            binder = service as? DeskService.LocalBinder
            binder?.addListener(statusListener)
        }
        override fun onServiceDisconnected(name: ComponentName?) {
            binder = null
            serviceStatus.text = "Layanan terputus"
        }
    }

    private inner class DashboardBridge {
        @JavascriptInterface
        fun openSettings() {
            runOnUiThread {
                if (!isFinishing && !isDestroyed) {
                    showSettings()
                }
            }
        }
    }

    private fun dp(value: Int): Int = (value * resources.displayMetrics.density).toInt()

    private fun isAllowedDeskUri(uri: Uri?): Boolean {
        if (uri == null) return false
        if (uri.toString() == "about:blank") return true
        return uri.scheme == "http" &&
            uri.host == "127.0.0.1" &&
            displayedPort > 0 &&
            uri.port == displayedPort
    }

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        // Configuration may contain API keys. Do not allow screenshots or backups.
        window.setFlags(WindowManager.LayoutParams.FLAG_SECURE, WindowManager.LayoutParams.FLAG_SECURE)
        migrateLegacyEnvIfNeeded()

        webView = WebView(this).apply {
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            settings.allowFileAccess = false
            settings.allowContentAccess = false
            settings.cacheMode = WebSettings.LOAD_NO_CACHE
            settings.mixedContentMode = WebSettings.MIXED_CONTENT_NEVER_ALLOW
            addJavascriptInterface(DashboardBridge(), "AndroidDesk")
            webChromeClient = object : WebChromeClient() {
                override fun onJsConfirm(
                    view: WebView?,
                    url: String?,
                    message: String?,
                    result: JsResult?
                ): Boolean {
                    if (result == null) return false
                    var handled = false
                    AlertDialog.Builder(this@MainActivity)
                        .setTitle("Konfirmasi")
                        .setMessage(message ?: "")
                        .setPositiveButton("Ya") { _, _ ->
                            handled = true
                            result.confirm()
                        }
                        .setNegativeButton("Batal") { _, _ ->
                            handled = true
                            result.cancel()
                        }
                        .setOnDismissListener {
                            if (!handled) result.cancel()
                        }
                        .show()
                    return true
                }

                override fun onJsAlert(
                    view: WebView?,
                    url: String?,
                    message: String?,
                    result: JsResult?
                ): Boolean {
                    if (result == null) return false
                    var handled = false
                    AlertDialog.Builder(this@MainActivity)
                        .setTitle("Informasi")
                        .setMessage(message ?: "")
                        .setPositiveButton("OK") { _, _ ->
                            handled = true
                            result.confirm()
                        }
                        .setOnDismissListener {
                            if (!handled) result.confirm()
                        }
                        .show()
                    return true
                }
            }
            webViewClient = object : WebViewClient() {
                override fun shouldOverrideUrlLoading(view: WebView?, request: WebResourceRequest?): Boolean {
                    val uri = request?.url ?: return true
                    if (isAllowedDeskUri(uri)) return false
                    if (uri.scheme == "https" && uri.host == "solscan.io" && SOLSCAN_TX_REGEX.matches(uri.toString())) {
                        runCatching { startActivity(Intent(Intent.ACTION_VIEW, uri)) }
                        return true
                    }
                    return true
                }

                override fun shouldInterceptRequest(view: WebView?, request: WebResourceRequest?): WebResourceResponse? {
                    val uri = request?.url
                    if (isAllowedDeskUri(uri)) return null
                    return WebResourceResponse(
                        "text/plain",
                        "utf-8",
                        403,
                        "Forbidden",
                        emptyMap(),
                        ByteArrayInputStream(ByteArray(0))
                    )
                }
            }
        }

        serviceStatus = TextView(this).apply {
            text = "Layanan berhenti"
            setTextColor(Color.parseColor("#E6EDF3"))
            textSize = 13f
            maxLines = 1
            ellipsize = TextUtils.TruncateAt.END
        }

        val startBtn = Button(this).apply {
            text = "Mulai"
            isAllCaps = false
            textSize = 12f
            minHeight = dp(36)
            minimumHeight = dp(36)
            minWidth = dp(64)
            minimumWidth = dp(64)
            setPadding(dp(10), dp(4), dp(10), dp(4))
            setOnClickListener { startDeskService(DeskService.ACTION_START) }
        }

        val stopBtn = Button(this).apply {
            text = "Hentikan"
            isAllCaps = false
            textSize = 12f
            minHeight = dp(36)
            minimumHeight = dp(36)
            minWidth = dp(72)
            minimumWidth = dp(72)
            setPadding(dp(10), dp(4), dp(10), dp(4))
            setOnClickListener { startDeskService(DeskService.ACTION_STOP) }
        }

        val settingsIconButton = ImageButton(this).apply {
            setImageResource(R.drawable.ic_settings)
            contentDescription = "Pengaturan"
            setBackgroundColor(Color.TRANSPARENT)
            setPadding(dp(8), dp(8), dp(8), dp(8))
            TooltipCompat.setTooltipText(this, "Pengaturan .env / AI / Wallet")
            setOnClickListener { showSettings() }
        }

        val topBar = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundColor(Color.parseColor("#0D1117"))
            setPadding(dp(12), dp(6), dp(8), dp(6))
            addView(serviceStatus, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
            addView(startBtn, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                marginStart = dp(6)
            })
            addView(stopBtn, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply {
                marginStart = dp(4)
            })
            addView(settingsIconButton, LinearLayout.LayoutParams(dp(40), dp(40)).apply {
                marginStart = dp(4)
            })
        }

        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            addView(topBar, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
            addView(webView, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f))
        }
        setContentView(layout)

        if (Build.VERSION.SDK_INT >= 33 &&
            ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED
        ) {
            requestPermissions(arrayOf(Manifest.permission.POST_NOTIFICATIONS), 1)
        }
    }

    private fun migrateLegacyEnvIfNeeded() {
        val legacy = getExternalFilesDir(null)?.let { File(it, ".env") } ?: return
        if (envFile.exists() || !legacy.exists()) return
        if (legacy.length() > EnvSettings.MAX_ENV_BYTES) {
            Toast.makeText(this, "File .env lama melebihi 64 KB dan tidak disalin.", Toast.LENGTH_LONG).show()
            return
        }
        try {
            writeEnvAtomically(legacy.readBytes())
            Toast.makeText(
                this,
                "Konfigurasi lama disalin ke penyimpanan privat. Hapus salinan .env eksternal secara manual.",
                Toast.LENGTH_LONG
            ).show()
        } catch (_: Exception) {
            Toast.makeText(this, "Gagal menyalin konfigurasi lama", Toast.LENGTH_LONG).show()
        }
    }

    private fun readCurrentEnvText(): String {
        return try {
            if (envFile.exists()) envFile.readText(Charsets.UTF_8) else EnvSettings.DEFAULT_ENV
        } catch (_: Exception) {
            EnvSettings.DEFAULT_ENV
        }
    }

    private fun writeEnvAtomically(bytes: ByteArray) {
        if (bytes.size > EnvSettings.MAX_ENV_BYTES) {
            throw IllegalArgumentException("Maksimum 64 KB")
        }
        val atomic = AtomicFile(envFile)
        var output: FileOutputStream? = null
        try {
            output = atomic.startWrite()
            output.write(bytes)
            atomic.finishWrite(output)
        } catch (e: Exception) {
            if (output != null) atomic.failWrite(output)
            throw e
        }
    }

    private fun applySavedSettingsAndReload() {
        if (DeskService.preferences(this).getBoolean(DeskService.KEY_ENABLED, false)) {
            displayedUrl = null
            displayedPort = -1
            webView.loadUrl("about:blank")
            Toast.makeText(this, "Disimpan. Memulai ulang desk…", Toast.LENGTH_LONG).show()
            startDeskService(DeskService.ACTION_RELOAD)
        } else {
            Toast.makeText(this, "Disimpan. Mulai layanan untuk menerapkan pengaturan.", Toast.LENGTH_LONG).show()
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
        if (bound) {
            binder?.removeListener(statusListener)
            unbindService(connection)
            binder = null
            bound = false
        }
        super.onStop()
    }

    private fun configureNoLearningIme(editText: EditText) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            editText.imeOptions = editText.imeOptions or EditorInfo.IME_FLAG_NO_PERSONALIZED_LEARNING
        }
    }

    private fun secretEditText(hintText: String): EditText = EditText(this).apply {
        hint = hintText
        inputType = InputType.TYPE_CLASS_TEXT or
            InputType.TYPE_TEXT_VARIATION_PASSWORD or
            InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
        setSingleLine(true)
        configureNoLearningIme(this)
    }

    private fun sectionHeader(title: String): TextView = TextView(this).apply {
        text = title
        textSize = 14f
        setTypeface(typeface, Typeface.BOLD)
        setPadding(0, dp(14), 0, dp(4))
    }

    private fun fieldLabel(label: String): TextView = TextView(this).apply {
        text = label
        textSize = 12f
        setPadding(0, dp(8), 0, dp(2))
    }

    private fun secureDialog(dialog: AlertDialog): AlertDialog {
        dialog.window?.setFlags(WindowManager.LayoutParams.FLAG_SECURE, WindowManager.LayoutParams.FLAG_SECURE)
        return dialog
    }

    private fun showSettings() {
        val rawEnv = readCurrentEnvText()
        val parsed = EnvSettings.parse(rawEnv)

        val container = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(20), dp(12), dp(20), dp(12))
        }

        val errorView = TextView(this).apply {
            setTextColor(Color.parseColor("#DC2626"))
            textSize = 12f
            visibility = View.GONE
            setPadding(0, 0, 0, dp(8))
        }
        container.addView(errorView)

        val (liveArmedNow, liveStatusMsg) = EnvSettings.diagnoseLiveStatus(parsed)
        val liveStatusBanner = TextView(this).apply {
            text = liveStatusMsg
            textSize = 12f
            setTypeface(typeface, Typeface.BOLD)
            setPadding(dp(10), dp(8), dp(10), dp(8))
            setBackgroundColor(
                when {
                    liveArmedNow -> Color.parseColor("#E6F4EC")
                    parsed.executionMode == "live" -> Color.parseColor("#FDECEC")
                    else -> Color.parseColor("#FEF6E4")
                }
            )
            setTextColor(
                when {
                    liveArmedNow -> Color.parseColor("#137333")
                    parsed.executionMode == "live" -> Color.parseColor("#C5221F")
                    else -> Color.parseColor("#B06000")
                }
            )
        }
        container.addView(liveStatusBanner, LinearLayout.LayoutParams(
            ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT
        ).apply { bottomMargin = dp(8) })

        container.addView(TextView(this).apply {
            text = "Konfigurasi disimpan privat lokal tanpa enkripsi tambahan. Untuk On-Chain Live Trade gunakan burner wallet terbatas; semua swap diverifikasi parser Solana & disimulasikan sebelum dikirim."
            textSize = 12f
        })

        // --- Section 1: Desk, Feed & Live On-Chain ---
        container.addView(sectionHeader("1. Umum & On-Chain Live"))

        container.addView(fieldLabel("Feed Pasar (DESK_MODE)"))
        val modeSpinner = Spinner(this).apply {
            adapter = ArrayAdapter(
                this@MainActivity,
                android.R.layout.simple_spinner_dropdown_item,
                listOf("Demo (Simulasi)", "Live (DexScreener + RPC + RugCheck)")
            )
            setSelection(if (parsed.mode == "live") 1 else 0)
        }
        container.addView(modeSpinner)

        container.addView(fieldLabel("Mode Eksekusi (DESK_EXECUTION_MODE)"))
        val execSpinner = Spinner(this).apply {
            adapter = ArrayAdapter(
                this@MainActivity,
                android.R.layout.simple_spinner_dropdown_item,
                listOf("Paper Trading", "Dry-Run (Simulasi RPC)", "LIVE ON-CHAIN (Jupiter + Sign + Send)")
            )
            setSelection(
                when (parsed.executionMode) {
                    "dryrun" -> 1
                    "live" -> 2
                    else -> 0
                }
            )
        }
        container.addView(execSpinner)

        val liveConfirmLabel = fieldLabel("Konfirmasi Dana Nyata (DESK_LIVE_CONFIRM)")
        val liveConfirmCheck = CheckBox(this).apply {
            text = "Saya paham risiko uang asli (isi ${EnvSettings.LIVE_CONFIRM_PHRASE})"
            isChecked = parsed.liveConfirm == EnvSettings.LIVE_CONFIRM_PHRASE
        }
        val liveConfirmInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = EnvSettings.LIVE_CONFIRM_PHRASE
            setText(parsed.liveConfirm)
            configureNoLearningIme(this)
        }
        liveConfirmCheck.setOnCheckedChangeListener { _, isChecked ->
            if (isChecked) {
                if (liveConfirmInput.text.toString().trim() != EnvSettings.LIVE_CONFIRM_PHRASE) {
                    liveConfirmInput.setText(EnvSettings.LIVE_CONFIRM_PHRASE)
                }
            } else if (liveConfirmInput.text.toString().trim() == EnvSettings.LIVE_CONFIRM_PHRASE) {
                liveConfirmInput.setText("")
            }
        }
        container.addView(liveConfirmLabel)
        container.addView(liveConfirmCheck)
        container.addView(liveConfirmInput)

        fun updateExecVisibility(isLive: Boolean) {
            liveConfirmLabel.visibility = if (isLive) View.VISIBLE else View.GONE
            liveConfirmCheck.visibility = if (isLive) View.VISIBLE else View.GONE
            liveConfirmInput.visibility = if (isLive) View.VISIBLE else View.GONE
        }
        updateExecVisibility(parsed.executionMode == "live")

        var initialExecSelection = true
        execSpinner.onItemSelectedListener = object : AdapterView.OnItemSelectedListener {
            override fun onItemSelected(parent: AdapterView<*>?, view: View?, position: Int, id: Long) {
                val isLive = position == 2
                updateExecVisibility(isLive)
                if (!initialExecSelection && isLive && modeSpinner.selectedItemPosition != 1) {
                    modeSpinner.setSelection(1)
                }
                initialExecSelection = false
            }
            override fun onNothingSelected(parent: AdapterView<*>?) {}
        }

        container.addView(fieldLabel("Ukuran per Trade USD (DESK_FIXED_TRADE_USD · 0 = % equity)"))
        val fixedTradeInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.fixedTradeUsd)
        }
        container.addView(fixedTradeInput)

        container.addView(fieldLabel("Maks Trade Live USD (DESK_MAX_LIVE_TRADE_USD)"))
        val maxTradeInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.maxLiveTradeUsd)
        }
        container.addView(maxTradeInput)

        container.addView(fieldLabel("Take-Profit 1 % (DESK_TAKE_PROFIT_PCT · 10–1000)"))
        val tp1Input = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.takeProfitPct)
        }
        container.addView(tp1Input)

        container.addView(fieldLabel("Jual di TP1 % (DESK_TAKE_PROFIT_FRAC · 10–100)"))
        val tp1FracInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.takeProfitFracPct)
        }
        container.addView(tp1FracInput)

        container.addView(fieldLabel("Trailing Giveback % (DESK_TRAIL_GIVEBACK_PCT · 3–50)"))
        val trailGiveInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.trailGivebackPct)
        }
        container.addView(trailGiveInput)

        container.addView(fieldLabel("Stop Loss % (DESK_STOP_LOSS_PCT · −25 s.d. −1)"))
        val stopLossInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL or InputType.TYPE_NUMBER_FLAG_SIGNED
            setText(parsed.stopLossPct)
        }
        container.addView(stopLossInput)

        container.addView(fieldLabel("Maks Posisi Terbuka (DESK_MAX_OPEN_POSITIONS · 1–20)"))
        val maxOpenPosInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            setText(parsed.maxOpenPositions)
        }
        container.addView(maxOpenPosInput)

        container.addView(fieldLabel("Cadangan Gas SOL Minimal (DESK_MIN_SOL_FOR_GAS)"))
        val minGasInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.minSolForGas)
        }
        container.addView(minGasInput)

        container.addView(fieldLabel("Interval Siklus (detik, min 2)"))
        val intervalInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.intervalSec)
        }
        container.addView(intervalInput)

        container.addView(fieldLabel("Timeout Konfirmasi TX detik (10–180)"))
        val confirmTimeoutInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            setText(parsed.txConfirmTimeoutSec)
        }
        container.addView(confirmTimeoutInput)

        container.addView(fieldLabel("Maks Price Impact % (0.5–25)"))
        val maxImpactInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.maxPriceImpactPct)
        }
        container.addView(maxImpactInput)

        container.addView(fieldLabel("RugCheck API URL HTTPS (DESK_RUGCHECK_BASE_URL)"))
        val rugCheckInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = EnvSettings.DEFAULT_RUGCHECK_URL
            setText(parsed.rugCheckBaseUrl)
            configureNoLearningIme(this)
        }
        container.addView(rugCheckInput)

        // --- Section 1b: Filter Scout (Batas Aman) ---
        container.addView(sectionHeader("Filter Scout & Keamanan (Batas Aman)"))
        container.addView(TextView(this).apply {
            text = "Mint/Freeze revoked, Dev <=3%, Bundled <=10% & verifikasi RPC/RugCheck tetap WAJIB."
            textSize = 11.5f
        })

        container.addView(fieldLabel("Min Likuiditas USD (5000–500000)"))
        val minLiqInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.minLiquidityUsd)
        }
        container.addView(minLiqInput)

        container.addView(fieldLabel("Maks Top 10 Holder % (10–50)"))
        val maxTop10Input = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.maxTop10Pct)
        }
        container.addView(maxTop10Input)

        container.addView(fieldLabel("Min LP Locked/Burned % (50–100)"))
        val minLpInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.minLpLockedPct)
        }
        container.addView(minLpInput)

        container.addView(fieldLabel("Maks Pump 1 Jam % (20–300)"))
        val maxChg1hInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.maxChange1hPct)
        }
        container.addView(maxChg1hInput)

        val allowT22Check = CheckBox(this).apply {
            text = "Izinkan Token-2022 Aman (hanya metadata; blokir TransferHook / PermanentDelegate / TransferFee)"
            isChecked = parsed.allowSafeToken2022
        }
        container.addView(allowT22Check)

        val trenchesEnabledCheck = CheckBox(this).apply {
            text = "Aktifkan Feed Trenches (Graduated New Pools · PumpSwap / Raydium / Meteora; bukan bonding curve, tetap wajib lolos RPC + RugCheck)"
            isChecked = parsed.trenchesEnabled
        }
        container.addView(trenchesEnabledCheck)

        container.addView(fieldLabel("Maks Umur Pool Trenches (menit · 0–1440, 0 = tanpa batas)"))
        val trenchesMaxAgeInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.trenchesMaxAgeMin)
        }
        container.addView(trenchesMaxAgeInput)

        val filterPresetRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, dp(4), 0, dp(4))
        }
        fun eqBtnParams() = LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f)
        filterPresetRow.addView(Button(this).apply {
            text = "Ketat (\$40k)"
            isAllCaps = false
            setOnClickListener {
                minLiqInput.setText("40000")
                maxTop10Input.setText("25")
                minLpInput.setText("90")
                maxChg1hInput.setText("80")
                allowT22Check.isChecked = false
            }
        }, eqBtnParams())
        filterPresetRow.addView(Button(this).apply {
            text = "Seimbang (\$15k)"
            isAllCaps = false
            setOnClickListener {
                minLiqInput.setText("15000")
                maxTop10Input.setText("35")
                minLpInput.setText("80")
                maxChg1hInput.setText("120")
                allowT22Check.isChecked = true
            }
        }, eqBtnParams())
        filterPresetRow.addView(Button(this).apply {
            text = "Aktif (\$10k)"
            isAllCaps = false
            setOnClickListener {
                minLiqInput.setText("10000")
                maxTop10Input.setText("40")
                minLpInput.setText("70")
                maxChg1hInput.setText("150")
                allowT22Check.isChecked = true
            }
        }, eqBtnParams())
        container.addView(filterPresetRow)

        container.addView(Button(this).apply {
            text = "Preset Trenches Graduated (\$10k · 180 menit)"
            isAllCaps = false
            setOnClickListener {
                minLiqInput.setText("10000")
                maxTop10Input.setText("40")
                minLpInput.setText("70")
                maxChg1hInput.setText("150")
                allowT22Check.isChecked = true
                trenchesEnabledCheck.isChecked = true
                trenchesMaxAgeInput.setText("180")
                Toast.makeText(this@MainActivity, "Preset Trenches Graduated diterapkan (Mint/Freeze & RugCheck tetap wajib). Klik Simpan.", Toast.LENGTH_SHORT).show()
            }
        })

        // --- Section 2: API LLM ---
        container.addView(sectionHeader("2. API LLM (Risk Gate)"))

        val llmEnabledCheck = CheckBox(this).apply {
            text = "Aktifkan API LLM untuk 6-agent"
            isChecked = parsed.llmEnabled
        }
        container.addView(llmEnabledCheck)

        container.addView(fieldLabel("Mode Gate AI (DESK_LLM_GATE)"))
        val llmGateSpinner = Spinner(this).apply {
            adapter = ArrayAdapter(
                this@MainActivity,
                android.R.layout.simple_spinner_dropdown_item,
                listOf("Advisory (Log analisis saja)", "Veto Gate (AI bisa tolak entry AVOID)")
            )
            setSelection(if (parsed.llmGate == "veto") 1 else 0)
        }
        container.addView(llmGateSpinner)

        container.addView(fieldLabel("Provider AI (DESK_LLM_PROVIDER)"))
        val providerSpinner = Spinner(this).apply {
            adapter = ArrayAdapter(
                this@MainActivity,
                android.R.layout.simple_spinner_dropdown_item,
                listOf(
                    "OpenAI-Compatible (OpenRouter / OpenAI / Custom)",
                    "xAI Console 2026 (Grok + X Search)",
                    "Vercel AI Gateway"
                )
            )
            setSelection(
                when (parsed.llmProvider) {
                    "xai" -> 1
                    "vercel" -> 2
                    else -> 0
                }
            )
        }
        container.addView(providerSpinner)

        val llmPresetRow = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            setPadding(0, dp(4), 0, dp(4))
        }
        val xaiPresetBtn = Button(this).apply {
            text = "Preset xAI + X Search"
            isAllCaps = false
        }
        val vercelPresetBtn = Button(this).apply {
            text = "Preset Vercel"
            isAllCaps = false
        }
        llmPresetRow.addView(xaiPresetBtn, eqBtnParams())
        llmPresetRow.addView(vercelPresetBtn, eqBtnParams())
        container.addView(llmPresetRow)

        val baseUrlLabel = fieldLabel("Base URL HTTPS (DESK_LLM_BASE_URL)")
        val baseUrlInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = "https://openrouter.ai/api/v1"
            setText(parsed.llmBaseUrl)
            configureNoLearningIme(this)
        }
        val vercelEndpointNote = TextView(this).apply {
            text = "Endpoint tetap Vercel: ${EnvSettings.VERCEL_BASE_URL}"
            textSize = 11.5f
            setPadding(0, dp(4), 0, dp(4))
        }
        container.addView(baseUrlLabel)
        container.addView(baseUrlInput)
        container.addView(vercelEndpointNote)

        val modelLabel = fieldLabel("Model AI (DESK_LLM_MODEL)")
        val modelInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = EnvSettings.DEFAULT_VERCEL_MODEL
            setText(parsed.llmModel)
            configureNoLearningIme(this)
        }
        container.addView(modelLabel)
        container.addView(modelInput)

        container.addView(fieldLabel("Cooldown AI (detik, mencegah pemborosan kuota)"))
        val cooldownInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER or InputType.TYPE_NUMBER_FLAG_DECIMAL
            setText(parsed.llmCooldownSec)
        }
        container.addView(cooldownInput)

        // OpenAI-compatible API key group
        val llmKeyGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val llmKeyStatus = if (parsed.hasLlmApiKey) "Tersimpan" else "Kosong"
        llmKeyGroup.addView(fieldLabel("API Key Provider (DESK_LLM_API_KEY) · Status: $llmKeyStatus"))
        val llmKeyInput = secretEditText("Kosongkan untuk mempertahankan kunci tersimpan")
        val clearLlmKeyCheck = CheckBox(this).apply { text = "Hapus DESK_LLM_API_KEY" }
        llmKeyGroup.addView(llmKeyInput)
        llmKeyGroup.addView(clearLlmKeyCheck)
        val clearXaiKeyCheck = CheckBox(this).apply {
            text = "Hapus XAI_API_KEY (tersimpan)"
            visibility = if (parsed.hasXaiApiKey) View.VISIBLE else View.GONE
        }
        llmKeyGroup.addView(clearXaiKeyCheck)
        container.addView(llmKeyGroup)

        // xAI Console 2026 (Responses API + X Search) group
        val xaiGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        xaiGroup.addView(TextView(this).apply {
            text = "Endpoint tetap xAI 2026: ${EnvSettings.XAI_BASE_URL}/responses (tool server-side x_search). Kredensial OpenRouter Anda tetap aman tersimpan."
            textSize = 11.5f
            setPadding(0, dp(4), 0, dp(4))
        })
        xaiGroup.addView(fieldLabel("Model xAI (DESK_XAI_MODEL)"))
        val xaiModelInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = EnvSettings.DEFAULT_XAI_MODEL
            setText(parsed.xaiModel)
            configureNoLearningIme(this)
        }
        xaiGroup.addView(xaiModelInput)
        val xaiKeyStatus = if (parsed.hasXaiApiKey) "Tersimpan" else "Kosong"
        xaiGroup.addView(fieldLabel("xAI Console API Key (XAI_API_KEY · console.x.ai) · Status: $xaiKeyStatus"))
        val xaiKeyInput = secretEditText("xai-... (kosongkan untuk pertahankan)")
        val clearXaiDirectCheck = CheckBox(this).apply { text = "Hapus XAI_API_KEY" }
        xaiGroup.addView(xaiKeyInput)
        xaiGroup.addView(clearXaiDirectCheck)
        val xaiXSearchCheck = CheckBox(this).apply {
            text = "Aktifkan Live X Search (x_search · 48 jam terakhir)"
            isChecked = parsed.xaiXSearch
        }
        val xaiWebSearchCheck = CheckBox(this).apply {
            text = "Aktifkan Web Search (opsional · biaya tambahan)"
            isChecked = parsed.xaiWebSearch
        }
        xaiGroup.addView(xaiXSearchCheck)
        xaiGroup.addView(xaiWebSearchCheck)
        xaiGroup.addView(fieldLabel("Filter Akun X Opsional (maks 10, pisahkan koma)"))
        val xaiHandlesInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = "mis. lookonchain,solana (kosong = seluruh X)"
            setText(parsed.xaiAllowedHandles)
            configureNoLearningIme(this)
        }
        xaiGroup.addView(xaiHandlesInput)
        container.addView(xaiGroup)

        // Vercel AI Gateway key group
        val vercelKeyGroup = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        val vercelKeyStatus = if (parsed.hasAiGatewayKey) "Tersimpan" else "Kosong"
        vercelKeyGroup.addView(fieldLabel("Vercel AI Gateway Key (AI_GATEWAY_API_KEY) · Status: $vercelKeyStatus"))
        val vercelKeyInput = secretEditText("Kosongkan untuk mempertahankan kunci tersimpan")
        val clearVercelKeyCheck = CheckBox(this).apply { text = "Hapus AI_GATEWAY_API_KEY" }
        vercelKeyGroup.addView(vercelKeyInput)
        vercelKeyGroup.addView(clearVercelKeyCheck)
        container.addView(vercelKeyGroup)

        fun updateProviderVisibility(pos: Int) {
            val isXai = pos == 1
            val isVercel = pos == 2
            baseUrlLabel.visibility = if (isXai || isVercel) View.GONE else View.VISIBLE
            baseUrlInput.visibility = if (isXai || isVercel) View.GONE else View.VISIBLE
            vercelEndpointNote.visibility = if (isVercel) View.VISIBLE else View.GONE
            modelLabel.visibility = if (isXai) View.GONE else View.VISIBLE
            modelInput.visibility = if (isXai) View.GONE else View.VISIBLE
            llmKeyGroup.visibility = if (isXai || isVercel) View.GONE else View.VISIBLE
            xaiGroup.visibility = if (isXai) View.VISIBLE else View.GONE
            vercelKeyGroup.visibility = if (isVercel) View.VISIBLE else View.GONE
        }
        updateProviderVisibility(providerSpinner.selectedItemPosition)

        providerSpinner.onItemSelectedListener = object : AdapterView.OnItemSelectedListener {
            override fun onItemSelected(parent: AdapterView<*>?, view: View?, position: Int, id: Long) {
                updateProviderVisibility(position)
            }
            override fun onNothingSelected(parent: AdapterView<*>?) {}
        }

        xaiPresetBtn.setOnClickListener {
            providerSpinner.setSelection(1)
            llmEnabledCheck.isChecked = true
            if (xaiModelInput.text.toString().isBlank()) {
                xaiModelInput.setText(EnvSettings.DEFAULT_XAI_MODEL)
            }
            xaiXSearchCheck.isChecked = true
            updateProviderVisibility(1)
            Toast.makeText(this, "Preset xAI Console 2026 + X Search dipilih. Isi XAI_API_KEY lalu simpan.", Toast.LENGTH_LONG).show()
        }

        vercelPresetBtn.setOnClickListener {
            providerSpinner.setSelection(2)
            llmEnabledCheck.isChecked = true
            modelInput.setText(EnvSettings.DEFAULT_VERCEL_MODEL)
            updateProviderVisibility(2)
            Toast.makeText(this, "Isi AI_GATEWAY_API_KEY lalu simpan. Model dapat diubah.", Toast.LENGTH_LONG).show()
        }

        // --- Section 3: Solana Wallet & RPC ---
        container.addView(sectionHeader("3. Solana Wallet & RPC"))
        container.addView(TextView(this).apply {
            text = "Gunakan burner wallet terbatas. Semua swap on-chain diverifikasi parser Solana (allowlist Jupiter v6, batas SOL outflow, blokir SetAuthority) dan disimulasikan sebelum broadcast."
            textSize = 11.5f
        })

        container.addView(fieldLabel("Solana RPC URL HTTPS (SOLANA_RPC_URL)"))
        val rpcInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_URI or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = "https://api.mainnet-beta.solana.com"
            setText(parsed.solanaRpcUrl)
            configureNoLearningIme(this)
        }
        container.addView(rpcInput)

        container.addView(fieldLabel("Solana Public Key Base58 (SOLANA_PUBLIC_KEY)"))
        val pubKeyInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            hint = "Opsional untuk dry-run"
            setText(parsed.solanaPublicKey)
            configureNoLearningIme(this)
        }
        container.addView(pubKeyInput)

        val privStatus = if (parsed.hasSolanaPrivateKey) "Tersimpan" else "Kosong"
        container.addView(fieldLabel("Solana Private Key (SOLANA_PRIVATE_KEY) · Status: $privStatus"))
        val privKeyInput = secretEditText("Base58 / [bytes JSON] / hex · kosongkan utk pertahankan")
        val clearPrivKeyCheck = CheckBox(this).apply { text = "Hapus SOLANA_PRIVATE_KEY" }
        container.addView(privKeyInput)
        container.addView(clearPrivKeyCheck)

        val jupStatus = if (parsed.hasJupiterApiKey) "Tersimpan" else "Kosong"
        container.addView(fieldLabel("Jupiter API Key (DESK_JUPITER_API_KEY · gratis portal.jup.ag) · Status: $jupStatus"))
        val jupKeyInput = secretEditText("Kosongkan utk pertahankan (disarankan utk Live 2026)")
        val clearJupKeyCheck = CheckBox(this).apply { text = "Hapus DESK_JUPITER_API_KEY" }
        container.addView(jupKeyInput)
        container.addView(clearJupKeyCheck)

        container.addView(fieldLabel("Slippage BPS (1–5000)"))
        val slippageInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            setText(parsed.slippageBps)
        }
        container.addView(slippageInput)

        container.addView(fieldLabel("Priority Fee (lamports)"))
        val priorityInput = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_NUMBER
            setText(parsed.priorityFeeLamports)
        }
        container.addView(priorityInput)

        // --- Section 4: Advanced .env Editor ---
        container.addView(sectionHeader("4. Lanjutan"))
        val advancedBtn = Button(this).apply {
            text = "Editor .env Lanjutan (Teks Biasa)"
            isAllCaps = false
        }
        container.addView(advancedBtn)

        val scroll = ScrollView(this).apply { addView(container) }
        val dialog = secureDialog(
            AlertDialog.Builder(this)
                .setTitle("Pengaturan Desk")
                .setView(scroll)
                .setNegativeButton("Batal", null)
                .setPositiveButton("Simpan & terapkan", null)
                .create()
        )

        advancedBtn.setOnClickListener {
            confirmAndOpenAdvancedEditor(dialog)
        }

        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
                val execSelection = when (execSpinner.selectedItemPosition) {
                    1 -> "dryrun"
                    2 -> "live"
                    else -> "paper"
                }
                val providerSelection = when (providerSpinner.selectedItemPosition) {
                    1 -> "xai"
                    2 -> "vercel"
                    else -> "openai-compatible"
                }
                val form = EnvFormInput(
                    mode = if (modeSpinner.selectedItemPosition == 1) "live" else "demo",
                    executionMode = execSelection,
                    intervalSec = intervalInput.text.toString(),
                    llmEnabled = llmEnabledCheck.isChecked,
                    llmProvider = providerSelection,
                    llmBaseUrl = baseUrlInput.text.toString(),
                    llmModel = modelInput.text.toString(),
                    llmCooldownSec = cooldownInput.text.toString(),
                    llmApiKey = buildSecretChange(llmKeyInput.text.toString(), clearLlmKeyCheck.isChecked),
                    aiGatewayKey = buildSecretChange(vercelKeyInput.text.toString(), clearVercelKeyCheck.isChecked),
                    clearXaiApiKey = clearXaiKeyCheck.isChecked,
                    solanaRpcUrl = rpcInput.text.toString(),
                    solanaPublicKey = pubKeyInput.text.toString(),
                    solanaPrivateKey = buildSecretChange(privKeyInput.text.toString(), clearPrivKeyCheck.isChecked),
                    slippageBps = slippageInput.text.toString(),
                    priorityFeeLamports = priorityInput.text.toString(),
                    liveConfirm = liveConfirmInput.text.toString(),
                    llmGate = if (llmGateSpinner.selectedItemPosition == 1) "veto" else "advisory",
                    maxLiveTradeUsd = maxTradeInput.text.toString(),
                    fixedTradeUsd = fixedTradeInput.text.toString(),
                    takeProfitPct = tp1Input.text.toString(),
                    takeProfitFracPct = tp1FracInput.text.toString(),
                    trailGivebackPct = trailGiveInput.text.toString(),
                    stopLossPct = stopLossInput.text.toString(),
                    minSolForGas = minGasInput.text.toString(),
                    txConfirmTimeoutSec = confirmTimeoutInput.text.toString(),
                    maxPriceImpactPct = maxImpactInput.text.toString(),
                    rugCheckBaseUrl = rugCheckInput.text.toString(),
                    jupiterApiKey = buildSecretChange(jupKeyInput.text.toString(), clearJupKeyCheck.isChecked),
                    minLiquidityUsd = minLiqInput.text.toString(),
                    maxTop10Pct = maxTop10Input.text.toString(),
                    minLpLockedPct = minLpInput.text.toString(),
                    maxChange1hPct = maxChg1hInput.text.toString(),
                    allowSafeToken2022 = allowT22Check.isChecked,
                    xaiModel = xaiModelInput.text.toString(),
                    xaiXSearch = xaiXSearchCheck.isChecked,
                    xaiWebSearch = xaiWebSearchCheck.isChecked,
                    xaiAllowedHandles = xaiHandlesInput.text.toString(),
                    xaiApiKey = buildSecretChange(xaiKeyInput.text.toString(), clearXaiDirectCheck.isChecked),
                    trenchesEnabled = trenchesEnabledCheck.isChecked,
                    trenchesMaxAgeMin = trenchesMaxAgeInput.text.toString(),
                    maxOpenPositions = maxOpenPosInput.text.toString()
                )
                val validationError = EnvSettings.validate(form)
                if (validationError != null) {
                    errorView.text = validationError
                    errorView.visibility = View.VISIBLE
                    scroll.smoothScrollTo(0, 0)
                    return@setOnClickListener
                }
                val updatedText = EnvSettings.apply(rawEnv, form)
                val bytes = updatedText.toByteArray(Charsets.UTF_8)
                if (bytes.size > EnvSettings.MAX_ENV_BYTES) {
                    errorView.text = "Konfigurasi melebihi batas 64 KB."
                    errorView.visibility = View.VISIBLE
                    scroll.smoothScrollTo(0, 0)
                    return@setOnClickListener
                }
                try {
                    writeEnvAtomically(bytes)
                    dialog.dismiss()
                    applySavedSettingsAndReload()
                } catch (_: Exception) {
                    errorView.text = "Gagal menyimpan pengaturan."
                    errorView.visibility = View.VISIBLE
                    scroll.smoothScrollTo(0, 0)
                }
            }
        }
        dialog.show()
    }

    private fun buildSecretChange(rawInput: String, clearChecked: Boolean): SecretChange {
        if (clearChecked) return SecretChange(SecretAction.CLEAR)
        val trimmed = rawInput.trim()
        return if (trimmed.isNotEmpty()) SecretChange(SecretAction.REPLACE, trimmed) else SecretChange(SecretAction.KEEP)
    }

    private fun confirmAndOpenAdvancedEditor(parentDialog: AlertDialog) {
        secureDialog(
            AlertDialog.Builder(this)
                .setTitle("Peringatan Editor Lanjutan")
                .setMessage("Editor .env lanjutan menampilkan API key dan Solana private key dalam teks biasa. Pastikan layar tidak terlihat orang lain.")
                .setNegativeButton("Batal", null)
                .setPositiveButton("Buka Editor") { _, _ ->
                    parentDialog.dismiss()
                    showAdvancedEnvEditor()
                }
                .create()
        ).show()
    }

    private fun showAdvancedEnvEditor() {
        val input = EditText(this).apply {
            inputType = InputType.TYPE_CLASS_TEXT or
                InputType.TYPE_TEXT_FLAG_MULTI_LINE or
                InputType.TYPE_TEXT_FLAG_NO_SUGGESTIONS
            setHorizontallyScrolling(false)
            minLines = 10
            maxLines = 18
            configureNoLearningIme(this)
            setText(readCurrentEnvText())
        }
        val layout = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(dp(20), dp(8), dp(20), 0)
            addView(TextView(context).apply {
                text = "Satu KEY=VALUE per baris. Kunci disimpan privat lokal tanpa enkripsi tambahan."
                textSize = 12f
            })
            addView(Button(context).apply {
                text = "Pakai Vercel AI Gateway"
                isAllCaps = false
                setOnClickListener {
                    input.setText(EnvSettings.applyVercelPreset(input.text.toString()))
                    Toast.makeText(this@MainActivity, "Isi AI_GATEWAY_API_KEY, lalu simpan.", Toast.LENGTH_LONG).show()
                }
            })
            addView(input)
        }
        val dialog = secureDialog(
            AlertDialog.Builder(this)
                .setTitle("Editor .env Lanjutan")
                .setView(layout)
                .setNegativeButton("Batal", null)
                .setPositiveButton("Simpan & mulai ulang", null)
                .create()
        )
        dialog.setOnShowListener {
            dialog.getButton(AlertDialog.BUTTON_POSITIVE).setOnClickListener {
                val bytes = input.text.toString().toByteArray(Charsets.UTF_8)
                if (bytes.size > EnvSettings.MAX_ENV_BYTES) {
                    input.error = "Maksimum 64 KB"
                    return@setOnClickListener
                }
                try {
                    writeEnvAtomically(bytes)
                    dialog.dismiss()
                    applySavedSettingsAndReload()
                } catch (_: Exception) {
                    input.error = "Gagal menyimpan pengaturan"
                }
            }
        }
        dialog.show()
    }

    override fun onDestroy() {
        webView.removeJavascriptInterface("AndroidDesk")
        webView.loadUrl("about:blank")
        (webView.parent as? ViewGroup)?.removeView(webView)
        webView.destroy()
        super.onDestroy()
    }

    companion object {
        private val SOLSCAN_TX_REGEX = Regex("^https://solscan\\.io/tx/[1-9A-HJ-NP-Za-km-z]{32,100}$")
    }
}
