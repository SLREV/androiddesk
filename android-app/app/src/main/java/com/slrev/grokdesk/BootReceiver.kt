package com.slrev.grokdesk

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import androidx.core.content.ContextCompat

class BootReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_BOOT_COMPLETED ||
            !DeskService.preferences(context).getBoolean(DeskService.KEY_ENABLED, false)) return
        // Android/OEM policies may reject background starts; the user can open the app to retry.
        try {
            ContextCompat.startForegroundService(context, Intent(context, DeskService::class.java).setAction(DeskService.ACTION_START))
        } catch (_: RuntimeException) { }
    }
}
