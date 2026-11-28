package com.slrev.grokdesk

import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.ServiceConnection
import android.os.IBinder
import androidx.core.content.ContextCompat
import androidx.test.core.app.ActivityScenario
import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import desk.Desk
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith
import java.util.concurrent.CountDownLatch
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit

@RunWith(AndroidJUnit4::class)
class DeskServiceTest {
    @Test fun serviceSurvivesActivityAndCanReloadAndStop() {
        val context = ApplicationProvider.getApplicationContext<Context>()
        val events = LinkedBlockingQueue<DeskService.Status>()
        val connected = CountDownLatch(1)
        val connection = object : ServiceConnection {
            override fun onServiceConnected(name: ComponentName?, service: IBinder?) {
                (service as DeskService.LocalBinder).addListener { events.offer(it) }
                connected.countDown()
            }
            override fun onServiceDisconnected(name: ComponentName?) {}
        }
        fun awaitStatus(expected: String): DeskService.Status {
            val deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(90)
            while (System.nanoTime() < deadline) {
                val event = events.poll(1, TimeUnit.SECONDS) ?: continue
                if (event.message == expected) return event
                if (event.message.startsWith("Gagal")) throw AssertionError(event.message)
            }
            throw AssertionError("Timed out waiting for $expected")
        }
        var activity = ActivityScenario.launch(MainActivity::class.java)
        context.bindService(Intent(context, DeskService::class.java), connection, Context.BIND_AUTO_CREATE)
        assertTrue(connected.await(10, TimeUnit.SECONDS))
        try {
            ContextCompat.startForegroundService(context, Intent(context, DeskService::class.java).setAction(DeskService.ACTION_START))
            assertNotNull(awaitStatus("Layanan berjalan").url)
            activity.close()
            assertTrue("closing Activity must not stop the desk", Desk.isRunning())
            activity = ActivityScenario.launch(MainActivity::class.java)
            ContextCompat.startForegroundService(context, Intent(context, DeskService::class.java).setAction(DeskService.ACTION_RELOAD))
            awaitStatus("Memulai layanan…")
            assertNotNull(awaitStatus("Layanan berjalan").url)
            context.startService(Intent(context, DeskService::class.java).setAction(DeskService.ACTION_STOP))
            awaitStatus("Layanan berhenti")
            assertFalse(Desk.isRunning())
            assertFalse(DeskService.preferences(context).getBoolean(DeskService.KEY_ENABLED, true))
        } finally {
            context.startService(Intent(context, DeskService::class.java).setAction(DeskService.ACTION_STOP))
            context.unbindService(connection)
            activity.close()
        }
    }
}
