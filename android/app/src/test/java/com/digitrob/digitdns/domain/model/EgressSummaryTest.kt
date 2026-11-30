package com.digitrob.digitdns.domain.model

import com.digitrob.digitdns.core.network.AgentDto
import org.junit.Assert.assertEquals
import org.junit.Test
import java.time.Instant

class EgressSummaryTest {

    private val now = Instant.parse("2026-11-30T12:00:00Z")

    private fun egress(
        id: String,
        enabled: Boolean,
        health: String,
        failClosed: Boolean = false,
        bytesIn: Long = 0,
        bytesOut: Long = 0,
    ) = EgressInfo(
        id = id,
        kind = "socks5",
        name = id,
        country = "",
        enabled = enabled,
        failClosed = failClosed,
        address = "",
        username = "",
        passwordSet = false,
        configSet = false,
        resolve = "",
        health = health,
        latencyMs = 0.0,
        lastError = "",
        lastSeen = "",
        bytesIn = bytesIn,
        bytesOut = bytesOut,
    )

    private fun agent(
        id: String,
        enabled: Boolean = true,
        online: Boolean? = null,
        lastSeen: String = "",
        bytesIn: Long = 0,
        bytesOut: Long = 0,
    ) = RelayAgentInfo.from(
        AgentDto(
            id = id,
            enabled = enabled,
            online = online,
            lastSeen = lastSeen,
            bytesIn = bytesIn,
            bytesOut = bytesOut,
        ),
    )

    @Test
    fun relayAgentsAreCountedAlongsideEveryEgress() {
        val counts = egressSummaryCounts(
            egresses = listOf(
                egress("wg", enabled = true, health = "online", failClosed = true, bytesIn = 100),
                egress("socks", enabled = true, health = "offline"),
                egress("old", enabled = false, health = "offline", bytesOut = 10),
            ),
            agents = listOf(
                agent("a1", online = true, lastSeen = now.minusSeconds(10).toString(), bytesOut = 50),
                agent("a2", online = false),
                agent("a3", enabled = false, online = true),
            ),
            now = now,
        )

        assertEquals(2, counts.healthy)
        assertEquals(2, counts.failed)
        assertEquals(1, counts.failClosed)
        assertEquals(160, counts.traffic)
    }

    @Test
    fun serverOnlineFlagWinsOverAFreshLookingHeartbeat() {
        val counts = egressSummaryCounts(
            egresses = emptyList(),
            agents = listOf(agent("stale", online = false, lastSeen = now.toString())),
            now = now,
        )

        assertEquals(0, counts.healthy)
        assertEquals(1, counts.failed)
    }

    @Test
    fun heartbeatFallbackStillMarksAnOldAgentFailed() {
        val counts = egressSummaryCounts(
            egresses = emptyList(),
            agents = listOf(agent("old", lastSeen = now.minusSeconds(91).toString())),
            now = now,
        )

        assertEquals(0, counts.healthy)
        assertEquals(1, counts.failed)
    }
}
