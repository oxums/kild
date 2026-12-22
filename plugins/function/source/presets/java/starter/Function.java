// A Kild function. handle answers HTTP (Triggers -> HTTP shows its URL),
// scheduled runs on its schedules, queue gets batches from its queues.
// Variables you set on the function arrive in System.getenv.
import com.sun.net.httpserver.HttpExchange;
import java.io.IOException;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.List;
import java.util.Map;

public class Function {
  public void handle(HttpExchange exchange) throws IOException {
    String name = "world";
    String query = exchange.getRequestURI().getRawQuery();
    for (String pair : query == null ? new String[0] : query.split("&")) {
      if (pair.startsWith("name=")) {
        name = URLDecoder.decode(pair.substring(5), StandardCharsets.UTF_8);
      }
    }
    System.out.println("Hello " + name + " from " + exchange.getRequestURI().getPath());

    String json = "{\"message\": \"Hello, " + escape(name) + "!\", \"at\": \"" + Instant.now() + "\"}";
    byte[] body = json.getBytes(StandardCharsets.UTF_8);
    exchange.getResponseHeaders().set("Content-Type", "application/json");
    exchange.sendResponseHeaders(200, body.length);
    exchange.getResponseBody().write(body);
  }

  public void scheduled(Map<String, Object> event) {
    System.out.println("Scheduled run (" + event.get("cron") + ")");
  }

  public List<String> queue(Map<String, Object> batch) {
    for (Object item : (List<?>) batch.get("messages")) {
      Map<?, ?> message = (Map<?, ?>) item;
      System.out.println(batch.get("queue") + ": " + message.get("body"));
    }
    return List.of(); // the ids of messages to deliver again later
  }

  // Java has no JSON of its own. For more than this, add a pom.xml with a library such as Jackson.
  private static String escape(String text) {
    return text.replace("\\", "\\\\").replace("\"", "\\\"").replaceAll("\\p{Cntrl}", " ");
  }
}
