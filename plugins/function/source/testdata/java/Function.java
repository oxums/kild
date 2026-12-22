// testdata/README.md in Java.
import com.sun.net.httpserver.HttpExchange;
import java.io.IOException;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

public class Function {
  public void handle(HttpExchange exchange) throws Exception {
    String path = exchange.getRequestURI().getPath();
    System.out.println("called " + path);
    switch (path) {
      case "/headers" -> {
        exchange.getResponseHeaders().set("x-one", "1");
        exchange.getResponseHeaders().add("set-cookie", "a=1");
        exchange.getResponseHeaders().add("set-cookie", "b=2");
        send(exchange, 201, "text/plain", "made");
      }
      case "/empty" -> {}
      case "/throw" -> throw new IllegalStateException("boom");
      case "/stream", "/cut" -> {
        exchange.getResponseHeaders().set("content-type", "text/plain");
        exchange.sendResponseHeaders(200, 0);
        try (var out = exchange.getResponseBody()) { // an exception closes it, and the answer is still cut
          out.write("one\n".getBytes());
          out.flush();
          Thread.sleep(path.equals("/cut") ? 100 : 1000);
          if (path.equals("/cut")) {
            throw new IllegalStateException("cut here");
          }
          out.write("two\n".getBytes());
        }
      }
      case "/early" -> {
        exchange.sendResponseHeaders(200, 0);
        exchange.getResponseBody().write("one\n".getBytes());
        throw new IllegalStateException("too early");
      }
      case "/slow" -> {
        Thread.sleep(1000);
        send(exchange, 200, "text/plain", "done");
      }
      default -> {
        String body = new String(exchange.getRequestBody().readAllBytes(), "UTF-8");
        String query = exchange.getRequestURI().getRawQuery();
        String token = System.getenv("KILD_TRIGGER_TOKEN");
        send(exchange, 200, "application/json", "{\"method\":" + json(exchange.getRequestMethod())
            + ",\"path\":" + json(path) + ",\"query\":" + json(query == null ? "" : query) + ",\"body\":" + json(body)
            + ",\"trigger\":" + json(exchange.getRequestHeaders().getFirst("x-kild-trigger"))
            + ",\"token\":" + json("".equals(token) ? null : token) + ",\"greeting\":" + json(System.getenv("GREETING")) + "}");
      }
    }
  }

  public boolean scheduled(Map<String, Object> event) {
    System.out.println("scheduled " + event.get("cron") + " " + event.get("scheduledTime"));
    if (event.get("cron").equals("throw")) {
      throw new IllegalStateException("boom");
    }
    return !event.get("cron").equals("no-retry");
  }

  public List<String> queue(Map<String, Object> batch) {
    List<String> retry = new ArrayList<>();
    for (Object item : (List<?>) batch.get("messages")) {
      Map<?, ?> message = (Map<?, ?>) item;
      System.out.println("message " + message.get("id") + " " + message.get("attempts") + " of " + batch.get("queue"));
      if (message.get("body") instanceof Map<?, ?> body) {
        if (Boolean.TRUE.equals(body.get("throw"))) {
          throw new IllegalStateException("boom");
        }
        if (Boolean.TRUE.equals(body.get("retry"))) {
          retry.add((String) message.get("id"));
        }
      }
    }
    return retry;
  }

  private static void send(HttpExchange exchange, int status, String type, String text) throws IOException {
    byte[] body = text.getBytes("UTF-8");
    exchange.getResponseHeaders().set("content-type", type);
    exchange.sendResponseHeaders(status, body.length);
    exchange.getResponseBody().write(body);
  }

  private static String json(String text) {
    if (text == null) {
      return "null";
    }
    StringBuilder out = new StringBuilder("\"");
    for (char c : text.toCharArray()) {
      out.append(c < ' ' || c == '"' || c == '\\' ? String.format("\\u%04x", (int) c) : String.valueOf(c));
    }
    return out.append('"').toString();
  }
}
