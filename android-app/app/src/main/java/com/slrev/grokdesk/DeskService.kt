package com.slrev.grokdesk

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.os.Binder
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import androidx.core.app.NotificationCompat
import desk.Desk
import java.io.File
import java.util.concurrent.Executors

/** Owns the Go runtime independently of the Activity. All Go lifecycle calls are serialized. */
class DeskService : Service() {
    data class Status(val message: String, val url: String? = null, val enabled: Boolean = false)
    inner class LocalBinder : Binder() {
        fun status(): Status = current
        fun addListener(listener: (Status) -> Unit) { observers.add(listener); listener(current) }
        fun removeListener(listener: (Status) -> Unit) { observers.remove(listener) }
    }

    private val binder = LocalBinder()
    private val main = Handler(Looper.getMainLooper())
    private val observers = mutableSetOf<(Status) -> Unit>()
    private var current = Status("Layanan berhenti")
    private var generation = 0
    private var foreground = false

    override fun onCreate() {
        super.onCreate()
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            getSystemService(NotificationManager::class.java).createNotificationChannel(
                NotificationChannel(CHANNEL, "Desk berjalan", NotificationManager.IMPORTANCE_LOW)
            )
        }
    }

    override fun onBind(intent: Intent?): IBinder = binder

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val action = intent?.action
        if (action == ACTION_STOP) {
            preferences(this).edit().putBoolean(KEY_ENABLED, false).apply()
            val revision = ++generation
            publish(Status("Menghentikan layanan…"))
            lifecycle.execute {
                try { Desk.stopDesk() } catch (_: Exception) { }
                savedUrl = null
                main.post {
                    if (revision == generation) {
                        publish(Status("Layanan berhenti"))
                        stopForeground(STOP_FOREGROUND_REMOVE)
                        foreground = false
                        stopSelfResult(startId)
                    }
                }
            }
            return START_NOT_STICKY
        }
        // A null intent is Android's sticky restart, not a new user request.
        if (action != ACTION_START && action != ACTION_RELOAD &&
            !(intent == null && preferences(this).getBoolean(KEY_ENABLED, false))) {
            stopSelfResult(startId)
            return START_NOT_STICKY
        }
        if (action == ACTION_RELOAD && !preferences(this).getBoolean(KEY_ENABLED, false)) {
            stopSelfResult(startId)
            return START_NOT_STICKY
        }
        preferences(this).edit().putBoolean(KEY_ENABLED, true).apply()
        val revision = ++generation
        // Must promote immediately, before potentially slow network or Go initialization.
        startForeground(NOTIFICATION_ID, notification("Memulai desk…"))
        foreground = true
        publish(Status("Memulai layanan…", enabled = true))
        lifecycle.execute {
            try {
                // An explicit reload replaces the old configuration; duplicate STARTs reuse it.
                if (action == ACTION_RELOAD) Desk.stopDesk()
                val dataDir = File(filesDir, "data").apply { mkdirs() }
                val url = Desk.startDesk("127.0.0.1", 8789, "", dataDir.absolutePath, File(filesDir, ".env").absolutePath)
                if (url.isNotEmpty()) savedUrl = url
                main.post {
                    if (revision == generation) {
                        // A duplicate START returns an empty URL when the controller is already running.
                        val readyUrl = url.takeIf { it.isNotEmpty() } ?: savedUrl
                        if (readyUrl.isNullOrEmpty()) fail(revision, startId) else {
                            savedUrl = readyUrl
                            publish(Status("Layanan berjalan", readyUrl, true))
                            getSystemService(NotificationManager::class.java).notify(NOTIFICATION_ID, notification("Desk berjalan di latar belakang"))
                        }
                    }
                }
            } catch (_: Exception) {
                main.post { fail(revision, startId) }
            }
        }
        return START_STICKY
    }

    private fun fail(revision: Int, startId: Int) {
        if (revision != generation) return
        savedUrl = null
        preferences(this).edit().putBoolean(KEY_ENABLED, false).apply()
        publish(Status("Gagal memulai desk. Periksa pengaturan lalu coba lagi."))
        if (foreground) stopForeground(STOP_FOREGROUND_REMOVE)
        foreground = false
        stopSelfResult(startId)
    }

    private fun publish(status: Status) { current = status; observers.toList().forEach { it(status) } }

    private fun notification(text: String): Notification {
        val open = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        val stop = PendingIntent.getService(this, 1, Intent(this, DeskService::class.java).setAction(ACTION_STOP), PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE)
        return NotificationCompat.Builder(this, CHANNEL)
            .setSmallIcon(android.R.drawable.stat_notify_sync)
            .setContentTitle("Grok Bot Desk")
            .setContentText(text)
            .setContentIntent(open)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .addAction(0, "Hentikan layanan", stop)
            .build()
    }

    override fun onDestroy() {
        ++generation
        observers.clear()
        // Normally the user stop already shut it down. Covers unexpected service destruction.
        lifecycle.execute { try { Desk.stopDesk() } catch (_: Exception) { }; savedUrl = null }
        super.onDestroy()
    }

    companion object {
        const val ACTION_START = "com.slrev.grokdesk.START"
        const val ACTION_STOP = "com.slrev.grokdesk.STOP"
        const val ACTION_RELOAD = "com.slrev.grokdesk.RELOAD"
        const val KEY_ENABLED = "enabled"
        private const val CHANNEL = "desk_service"
        private const val NOTIFICATION_ID = 8789
        // Process-wide queue also serializes shutdown when Android recreates the service.
        private val lifecycle = Executors.newSingleThreadExecutor()
        @Volatile private var savedUrl: String? = null
        fun preferences(context: Context) = context.getSharedPreferences("desk_service", Context.MODE_PRIVATE)
    }
}
