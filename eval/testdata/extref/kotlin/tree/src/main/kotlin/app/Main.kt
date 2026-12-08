package app

import example.lib.Codec

fun run(c: Codec): Int {
    return c.parse("x") + Codec.LIMIT
}

fun main() {
    println(run(Codec()))
}
