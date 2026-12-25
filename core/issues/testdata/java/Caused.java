public class Caused {
    static void connect() {
        throw new IllegalStateException("pool is closed");
    }

    static void load() {
        try {
            connect();
        } catch (IllegalStateException e) {
            throw new RuntimeException("loading orders failed", e);
        }
    }

    public static void main(String[] args) {
        load();
    }
}
