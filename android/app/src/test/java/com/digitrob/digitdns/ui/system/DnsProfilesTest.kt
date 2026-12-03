package com.digitrob.digitdns.ui.system

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/** The generated Apple profile must use the identifier iOS/macOS recognise. */
class DnsProfilesTest {

    private fun payloadTypes(xml: String): List<String> =
        Regex("""<key>PayloadType</key>\s*<string>([^<]+)</string>""")
            .findAll(xml)
            .map { it.groupValues[1] }
            .toList()

    @Test
    fun dohProfileUsesAppleDnsSettingsPayload() {
        val xml = buildMobileconfig(
            transport = "doh",
            host = "dns.example.com",
            endpoint = "https://dns.example.com:8443/dns-query",
        )

        assertEquals(
            listOf("com.apple.dnsSettings.managed", "Configuration"),
            payloadTypes(xml),
        )
        assertFalse(xml.contains("com.apple.dns.managed"))
        assertTrue(xml.contains("<key>ServerURL</key>"))
        assertTrue(xml.contains("<string>HTTPS</string>"))
    }

    @Test
    fun dotProfileUsesAppleDnsSettingsPayload() {
        val xml = buildMobileconfig(
            transport = "dot",
            host = "dns.example.com",
            endpoint = "tls://dns.example.com:853",
        )

        assertEquals(
            listOf("com.apple.dnsSettings.managed", "Configuration"),
            payloadTypes(xml),
        )
        assertFalse(xml.contains("com.apple.dns.managed"))
        assertTrue(xml.contains("<key>ServerAddresses</key>"))
        assertTrue(xml.contains("<string>TLS</string>"))
    }
}
