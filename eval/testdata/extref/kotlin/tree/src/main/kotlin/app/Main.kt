package app

import example.lib.Codec
import example.lib.Options

class Service(private val codec: Codec) {
    fun handle(s: String): Int = codec.parse(s)
    fun strict(): Options = codec.options().withStrict(true)
}

fun run(c: Codec): Int {
    return c.parse("x") + Codec.LIMIT
}

fun build(): Int {
    val c = Codec.of("json")
    val o = c.options()
    o.strict = true
    return listOf(c).sumOf { it.parse("y") }
}

fun main() {
    println(run(Codec()))
    println(Service(Codec()).handle("z"))
}
