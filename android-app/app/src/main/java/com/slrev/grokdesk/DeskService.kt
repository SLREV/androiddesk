package com.slrev.grokdesk

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Binder
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat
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

    private fun promoteForeground(text: String) {
        val type = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC
        } else {
            0
        }
        ServiceCompat.startForeground(this, NOTIFICATION_ID, notification(text), type)
        foreground = true
    }

    private fun demoteForeground() {
        if (foreground) {
            ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
            foreground = false
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val action = intent?.action
        if (action == ACTION_STOP) {
            preferences(this).edit().putBoolean(KEY_ENABLED, false).apply()
            val revision = ++generation
            savedUrl = null
            publish(Status("Menghentikan layanan…"))
            lifecycle.execute {
                try { Desk.stopDesk() } catch (_: Exception) { }
                main.post {
                    if (revision == generation) {
                        savedUrl = null
                        publish(Status("Layanan berhenti"))
                        demoteForeground()
                        stopSelfResult(startId)
                    }
                }
            }
            return START_NOT_STICKY
        }

        val enabledPref = preferences(this).getBoolean(KEY_ENABLED, false)
        // A null intent is Android's sticky restart, not a new user request.
        if (action != ACTION_START && action != ACTION_RELOAD && !(intent == null && enabledPref)) {
            stopSelfResult(startId)
            return START_NOT_STICKY
        }
        if (action == ACTION_RELOAD && !enabledPref) {
            // ACTION_RELOAD may have been sent via startForegroundService before a concurrent STOP.
            // Satisfy Android's startForeground contract before stopping to prevent RemoteServiceException.
            promoteForeground("Layanan berhenti")
            demoteForeground()
            stopSelfResult(startId)
            return START_NOT_STICKY
        }

        preferences(this).edit().putBoolean(KEY_ENABLED, true).apply()
        val revision = ++generation
        // Must promote immediately, before potentially slow network or Go initialization.
        promoteForeground("Memulai desk…")
        publish(Status("Memulai layanan…", enabled = true))
        val dataDirPath = File(filesDir, "data").apply { mkdirs() }.absolutePath
        val envFilePath = File(filesDir, ".env").absolutePath

        lifecycle.execute {
            try {
                // An explicit reload replaces the old configuration; duplicate STARTs reuse it.
                if (action == ACTION_RELOAD) Desk.stopDesk()
                val url = Desk.startDesk("127.0.0.1", 0, "", dataDirPath, envFilePath)
                main.post {
                    if (revision == generation) {
                        // A duplicate START returns an empty URL when the controller is already running.
                        val readyUrl = url.takeIf { it.isNotEmpty() } ?: savedUrl
                        if (readyUrl.isNullOrEmpty()) {
                            fail(revision, startId)
                        } else {
                            savedUrl = readyUrl
                            publish(Status("Layanan berjalan", readyUrl, true))
                            getSystemService(NotificationManager::class.java)
                                .notify(NOTIFICATION_ID, notification("Desk berjalan di latar belakang"))
                        }
                    }
                }
            } catch (_: Exception) {
                main.post { fail(revision, startId) }
            }
        }
        return START_STICKY
    }

    override fun onTimeout(startId: Int) {
        val revision = ++generation
        savedUrl = null
        publish(Status("Layanan dihentikan oleh batas waktu Android"))
        demoteForeground()
        lifecycle.execute {
            try { Desk.stopDesk() } catch (_: Exception) { }
            main.post {
                if (revision == generation) {
                    stopSelfResult(startId)
                }
            }
        }
    }

    private fun fail(revision: Int, startId: Int) {
        if (revision != generation) return
        savedUrl = null
        preferences(this).edit().putBoolean(KEY_ENABLED, false).apply()
        publish(Status("Gagal memulai desk. Periksa pengaturan lalu coba lagi."))
        demoteForeground()
        stopSelfResult(startId)
    }

    private fun publish(status: Status) { current = status; observers.toList().forEach { it(status) } }

    private fun notification(text: String): Notification {
        val open = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val stop = PendingIntent.getService(
            this,
            1,
            Intent(this, DeskService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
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
        savedUrl = null
        observers.clear()
        // Normally the user stop already shut it down. Covers unexpected service destruction.
        lifecycle.execute { try { Desk.stopDesk() } catch (_: Exception) { } }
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
        // Confined to the main thread.
        private var savedUrl: String? = null
        fun preferences(context: Context) = context.getSharedPreferences("desk_service", Context.MODE_PRIVATE)
    }
}
