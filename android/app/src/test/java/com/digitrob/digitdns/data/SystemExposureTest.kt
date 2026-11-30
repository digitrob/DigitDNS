package com.digitrob.digitdns.data

import org.junit.Assert.assertEquals
import org.junit.Test

/**
 * The System card's API exposure line. The server's structured bind rule is the
 * source when its raw label still names the setting, so 0.0.0.0 reads as a
 * reachable-from-anywhere state instead of an address an operator has to decode.
 */
class SystemExposureTest {

    @Test
    fun `wildcard bind is all interfaces`() {
        assertEquals("All interfaces", friendlyApiExposure("api_bind = 0.0.0.0", "0.0.0.0", emptyList()))
        assertEquals("All interfaces", friendlyApiExposure("api_bind = ::", "::", emptyList()))
    }

    @Test
    fun `loopback and an unset bind are local only`() {
        assertEquals("Local only", friendlyApiExposure("api_bind = 127.0.0.1 (default)", "", emptyList()))
        assertEquals("Local only", friendlyApiExposure("api_bind = 127.0.0.1", "127.0.0.1", emptyList()))
        assertEquals("Local only", friendlyApiExposure("api_bind = ::1", "::1", emptyList()))
    }

    @Test
    fun `a single allowlist rule names the network`() {
        assertEquals(
            "Restricted: 10.0.0.0/8",
            friendlyApiExposure("api_bind_list = 10.0.0.0/8", "", listOf("10.0.0.0/8")),
        )
    }

    @Test
    fun `several allowlist rules are counted`() {
        assertEquals(
            "Restricted: 2 networks",
            friendlyApiExposure("api_bind_list = 10.0.0.0/8, 192.168.0.0/16", "", listOf("10.0.0.0/8", "192.168.0.0/16")),
        )
    }

    @Test
    fun `an allow-all rule is all interfaces`() {
        assertEquals(
            "All interfaces",
            friendlyApiExposure("api_bind_list = 0.0.0.0/0", "", listOf("0.0.0.0/0")),
        )
    }

    @Test
    fun `a friendly label from a newer server is left alone`() {
        assertEquals("Private network", friendlyApiExposure("Private network", "10.0.0.0/8", listOf("10.0.0.0/8")))
    }
}
