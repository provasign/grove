package app

import example.lib.*

fun describe(c: Codec?): String {
    if (c == null || !c.isReady) return ""
    return c.name() + c?.parse("q")
}
