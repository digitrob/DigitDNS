package com.digitrob.digitdns.domain.model

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class LoginQrTest {

    @Test
    fun `parses an admin pairing ticket`() {
        val qr = LoginQrParser.parse(
            "digitdns://pair?o=https%3A%2F%2Fpanel.example%3A27586&p=abc123&t=deadbeef",
        )
        assertTrue(qr is LoginQr.Pair)
        qr as LoginQr.Pair
        assertEquals("https://panel.example:27586", qr.origin)
        assertEquals("abc123", qr.adminPath)
        assertEquals("deadbeef", qr.ticket)
    }

    @Test
    fun `parses a subscription QR with a secret`() {
        val qr = LoginQrParser.parse(
            "digitdns://sub?link=https%3A%2F%2Fdns.example%2Fsub%2Fabcdef&secret=s3cret",
        )
        assertTrue(qr is LoginQr.Subscription)
        qr as LoginQr.Subscription
        assertEquals("abcdef", qr.link.token)
        assertEquals("s3cret", qr.secret)
    }

    @Test
    fun `accepts a plain subscription link`() {
        val qr = LoginQrParser.parse("https://dns.example/ip/abcdef")
        assertTrue(qr is LoginQr.Subscription)
        qr as LoginQr.Subscription
        assertEquals("https://dns.example/sub/abcdef", qr.link.portalUrl)
        assertEquals("", qr.secret)
    }

    @Test
    fun `rejects unrelated text`() {
        assertNull(LoginQrParser.parse("hello"))
        assertNull(LoginQrParser.parse("digitdns://pair?o=https%3A%2F%2Fx&p=&t=abc"))
    }
}
