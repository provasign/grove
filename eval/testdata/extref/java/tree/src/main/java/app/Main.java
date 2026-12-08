package app;

import example.lib.Codec;

public class Main {
    static int run(Codec c) {
        return c.parse("x") + Codec.LIMIT;
    }

    public static void main(String[] args) {
        System.out.println(run(new Codec()));
    }
}
