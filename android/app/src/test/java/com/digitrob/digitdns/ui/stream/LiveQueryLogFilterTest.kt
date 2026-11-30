package com.digitrob.digitdns.ui.stream

import com.digitrob.digitdns.core.notifications.QueryEvent
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class LiveQueryLogFilterTest {

    private val lan = QueryEvent(domain = "1.2.168.192.in-addr.arpa")
    private val publicReverse = QueryEvent(domain = "4.4.8.8.in-addr.arpa")
    private val normal = QueryEvent(domain = "example.com")

    @Test
    fun `private reverse names are recognised`() {
        assertTrue(isPrivateReverseDomain(lan.domain))
        assertTrue(isPrivateReverseDomain("117.195.68.100.in-addr.arpa"))
        assertTrue(isPrivateReverseDomain("1.0.0.127.in-addr.arpa"))
        assertFalse(isPrivateReverseDomain(publicReverse.domain))
        assertFalse(isPrivateReverseDomain(normal.domain))
    }

    @Test
    fun `hide LAN keeps public and normal rows`() {
        val state = LiveQueryLogUiState(
            buffer = listOf(lan, publicReverse, normal),
            hideLanReverse = true,
        )
        assertEquals(listOf(publicReverse, normal), state.visible)
    }

    @Test
    fun `filter off keeps every row`() {
        val state = LiveQueryLogUiState(
            buffer = listOf(lan, publicReverse, normal),
            hideLanReverse = false,
        )
        assertEquals(listOf(lan, publicReverse, normal), state.visible)
    }
}
