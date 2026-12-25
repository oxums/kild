public class Suppressed {
    static class Conn implements AutoCloseable {
        public void close() {
            throw new IllegalStateException("close failed");
        }
    }

    static void query() throws Exception {
        try (Conn c = new Conn()) {
            throw new java.io.IOException("Connection reset");
        }
    }

    public static void main(String[] args) {
        try {
            query();
        } catch (Exception e) {
            e.printStackTrace();
        }
    }
}
