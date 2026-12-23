// Kild's Java function shim (f/source). It serves the user's class (KILD_CLASS)
// over HTTP on $PORT with the JDK's own server: handle(HttpExchange) answers
// HTTP, scheduled(Map) runs on schedules, queue(Map) gets batches. ../README.md
// is the protocol. start.sh starts it and hands over the trigger token.
package kild;

import com.sun.net.httpserver.Headers;
import com.sun.net.httpserver.HttpContext;
import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpPrincipal;
import com.sun.net.httpserver.HttpServer;
import java.io.FilterOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.lang.reflect.InvocationTargetException;
import java.lang.reflect.Method;
import java.lang.reflect.Modifier;
import java.net.InetSocketAddress;
import java.net.URI;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Collection;
import java.util.LinkedHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import sun.misc.Signal;

public final class Shim {
  private static final Duration STOP_TIMEOUT = Duration.ofSeconds(10);

  private final String token;
  private final Object function; // null when every handler is static
  private final Method handle;
  private final Method scheduled;
  private final Method queue;

  private Shim(String token, Class<?> type) throws ReflectiveOperationException {
    this.token = token;
    handle = find(type, "handle", HttpExchange.class);
    scheduled = find(type, "scheduled", Map.class);
    queue = find(type, "queue", Map.class);
    boolean instance = false;
    for (Method method : new Method[] {handle, scheduled, queue}) {
      instance |= method != null && !Modifier.isStatic(method.getModifiers());
    }
    if (instance) {
      var constructor = type.getDeclaredConstructor();
      constructor.setAccessible(true);
      function = constructor.newInstance();
    } else {
      function = null;
    }
  }

  private static Method find(Class<?> type, String name, Class<?> parameter) {
    try {
      Method method = type.getMethod(name, parameter);
      method.setAccessible(true); // the class itself need not be public
      return method;
    } catch (NoSuchMethodException e) {
      return null;
    }
  }

  public static void main(String[] args) {
    try {
      start();
    } catch (Throwable e) {
      (e instanceof InvocationTargetException ? e.getCause() : e).printStackTrace();
      System.err.println("kild: the function did not start, the error is above. Fix it and deploy again."
          + (e instanceof ClassNotFoundException || e instanceof NoSuchMethodException
              ? " Its class needs the name of its file and a constructor without parameters." : ""));
      System.exit(1); // the class may have left threads behind that would keep the process
    }
  }

  private static void start() throws Exception {
    String token = new String(System.in.readAllBytes(), StandardCharsets.UTF_8).strip();
    Map<String, String> env = System.getenv();
    int port = Integer.parseInt(env.getOrDefault("PORT", "8080"));
    Shim shim = new Shim(token, Class.forName(env.getOrDefault("KILD_CLASS", "Function")));

    // The JDK's server reads these once, when it loads. Without the first, small
    // flushed writes wait for the client's acknowledgement. The second is how much
    // of a body the function did not read is taken off the wire after the answer:
    // past it the connection is reset, and the client may lose the answer.
    defaultProperty("sun.net.httpserver.nodelay", "true");
    defaultProperty("sun.net.httpserver.drainAmount", String.valueOf(64 << 20));
    // The router closes idle connections: closed here, one could just be taking the next call. In seconds.
    defaultProperty("sun.net.httpserver.idleInterval", "86400");
    HttpServer server = HttpServer.create(new InetSocketAddress("0.0.0.0", port), 1024);
    // Before Java 24 a virtual thread that waits inside synchronized, as this server's reads of a body
    // and many database drivers do, holds a processor: a few slow clients would stop the function.
    ExecutorService calls = Runtime.version().feature() < 24 ? Executors.newCachedThreadPool() : Executors.newVirtualThreadPerTaskExecutor();
    server.setExecutor(calls);
    server.createContext("/", http -> {
      try {
        shim.serve(http);
      } catch (Error e) {
        throw new IOException(e); // the server closes the connection for an Exception only
      }
    });
    server.start();
    // Not a shutdown hook: hooks run all at once, so the function's own would
    // close its database under the calls in progress, and the code would be 143.
    for (String name : List.of("TERM", "INT")) {
      Signal.handle(new Signal(name), signal -> stop(server, calls));
    }
    System.out.println("kild: " + env.getOrDefault("KILD_ENTRY", "/app/Function.java") + " listening on :" + port);
  }

  private static void defaultProperty(String name, String value) {
    if (System.getProperty(name) == null) {
      System.setProperty(name, value);
    }
  }

  private static void stop(HttpServer server, ExecutorService calls) {
    // Not virtual: calls that only compute may hold every carrier thread.
    Thread.ofPlatform().daemon().start(() -> {
      try {
        Thread.sleep(STOP_TIMEOUT);
      } catch (InterruptedException e) {
        // nobody interrupts it
      }
      Runtime.getRuntime().halt(0);
    });
    // stop() closes the listening socket at once, but then waits for answers that
    // were cut, which never finish: only the calls themselves are waited for here.
    Thread.ofPlatform().daemon().start(() -> server.stop((int) STOP_TIMEOUT.toSeconds()));
    calls.close();
    System.exit(0);
  }

  // One request. An exception that leaves this method closes the connection as it
  // is, which is how the client sees that an answer was cut.
  private void serve(HttpExchange http) throws IOException {
    Headers headers = http.getRequestHeaders();
    String kind = headers.getFirst("x-kild-trigger");
    String sent = headers.getFirst("x-kild-trigger-token");
    boolean trigger = kind != null && !kind.isEmpty() && sent != null && !token.isEmpty()
        && MessageDigest.isEqual(sent.getBytes(StandardCharsets.UTF_8), token.getBytes(StandardCharsets.UTF_8));
    Call call = new Call(http);
    try {
      if (trigger) {
        trigger(kind, Json.object(http.getRequestBody().readAllBytes()), call);
      } else if (handle == null) {
        problem(call, 501, "No fetch handler", "This function has no handle method, so it cannot answer HTTP. "
            + "Add one to its class: public void handle(HttpExchange exchange) throws IOException { ... }.");
      } else {
        invoke(handle, call);
      }
    } catch (InvocationTargetException | TooDeep e) {
      Throwable cause = e instanceof TooDeep ? e : e.getCause();
      cause.printStackTrace();
      if (call.complete) {
        return;
      }
      if (call.began) {
        // What was written goes out first: a client may send a request again whose connection closed without a byte.
        http.getResponseBody().flush();
        throw new IOException("the answer was cut", cause);
      }
      problem(call, 500, "The function threw", cause + ". The stack trace is in the function's logs.");
    }
    try {
      call.finish();
    } catch (IOException e) {
      System.err.println("kild: the answer to " + http.getRequestMethod() + " " + http.getRequestURI().getRawPath()
          + " was cut: " + e.getMessage() + ". The client left, or the function wrote less than the length it announced.");
      throw e;
    }
  }

  private Object invoke(Method handler, Object argument) throws InvocationTargetException {
    try {
      return handler.invoke(function, argument);
    } catch (IllegalAccessException e) {
      throw new IllegalStateException(e); // setAccessible was called
    }
  }

  private void trigger(String kind, Map<String, Object> body, Call call) throws IOException, InvocationTargetException {
    switch (kind) {
      case "schedule" -> {
        if (scheduled == null) {
          problem(call, 501, "No scheduled handler", "This function has a schedule but no scheduled method. "
              + "Add one to its class: public void scheduled(Map<String, Object> event) { ... }, or remove the schedule.");
          return;
        }
        Map<String, Object> event = new LinkedHashMap<>();
        event.put("cron", text(body.get("cron")));
        event.put("scheduledTime", number(body.get("scheduledTime"), System.currentTimeMillis()));
        boolean retry = !Boolean.FALSE.equals(invoke(scheduled, event));
        call.getResponseHeaders().set("x-kild-retry", String.valueOf(retry));
        call.sendResponseHeaders(204, -1);
      }
      case "queue" -> {
        if (queue == null) {
          problem(call, 501, "No queue handler", "This function consumes a queue but has no queue method. "
              + "Add one to its class: public void queue(Map<String, Object> batch) { ... }, or remove the queue trigger.");
          return;
        }
        List<Object> messages = new ArrayList<>();
        for (Object item : body.get("messages") instanceof List<?> list ? list : List.of()) {
          if (item instanceof Map<?, ?> raw) {
            Map<String, Object> message = new LinkedHashMap<>();
            message.put("id", text(raw.get("id")));
            message.put("body", raw.get("body"));
            message.put("attempts", number(raw.get("attempts"), 1));
            message.put("timestamp", number(raw.get("timestamp"), System.currentTimeMillis()));
            messages.add(message);
          }
        }
        Map<String, Object> batch = new LinkedHashMap<>();
        batch.put("queue", text(body.get("queue")));
        batch.put("messages", messages);
        Set<String> retry = new LinkedHashSet<>();
        for (Object id : invoke(queue, batch) instanceof Collection<?> ids ? ids : List.of()) {
          if (id instanceof String name) {
            retry.add(Json.quote(name));
          }
        }
        send(call, 200, "application/json", "{\"retry\":[" + String.join(",", retry) + "]}");
      }
      default -> problem(call, 400, "Unknown trigger", "x-kild-trigger " + kind + " is not one of schedule, queue.");
    }
  }

  private static String text(Object value) {
    return value == null ? "" : value.toString();
  }

  private static long number(Object value, long missing) {
    return value instanceof Number number ? number.longValue() : missing;
  }

  private static void problem(Call call, int status, String title, String detail) throws IOException {
    call.reset();
    send(call, status, "application/problem+json",
        "{\"title\":" + Json.quote(title) + ",\"detail\":" + Json.quote(detail) + "}");
  }

  private static void send(Call call, int status, String type, String text) throws IOException {
    byte[] body = text.getBytes(StandardCharsets.UTF_8);
    call.getResponseHeaders().set("Content-Type", type);
    call.sendResponseHeaders(status, body.length);
    call.getResponseBody().write(body);
  }

  // The exchange the function sees. It differs from the JDK's in three ways.
  // Closing the exchange or its body only flushes: the last chunk is written when
  // the function returned, so that a try-with-resources that an exception leaves
  // does not make half an answer look whole. HEAD takes a length and a body like
  // GET and drops the body. The trigger headers are gone.
  private static final class Call extends HttpExchange {
    private final HttpExchange http;
    private final Headers requestHeaders;
    private OutputStream body;
    boolean began; // the status and headers are on their way
    boolean complete; // and nothing follows them

    Call(HttpExchange http) {
      this.http = http;
      Headers copy = new Headers(http.getRequestHeaders());
      copy.remove("x-kild-trigger");
      copy.remove("x-kild-trigger-token");
      requestHeaders = Headers.of(copy);
      reset();
    }

    // Drops what the function prepared for an answer that never began.
    void reset() {
      http.getResponseHeaders().clear();
      body = isHead() ? OutputStream.nullOutputStream() : new Body(http.getResponseBody());
    }

    private boolean isHead() {
      return http.getRequestMethod().equals("HEAD");
    }

    @Override
    public void sendResponseHeaders(int status, long length) throws IOException {
      Headers headers = http.getResponseHeaders();
      // A function that passes on another server's headers must not announce its framing.
      headers.remove("Transfer-Encoding");
      if (!isHead()) {
        headers.remove("Content-Length");
      } else if (length > 0) {
        headers.set("Content-Length", String.valueOf(length));
      }
      boolean empty = isHead() || length == -1 || status < 200 || status == 204 || status == 304;
      http.sendResponseHeaders(status, empty ? -1 : length);
      began = true;
      complete = empty;
    }

    void finish() throws IOException {
      if (!began) {
        sendResponseHeaders(204, -1);
      }
      if (!complete) {
        body.close(); // the function may have put its own stream around it
        http.getResponseBody().close();
      }
    }

    @Override
    public void close() {
      try {
        body.close();
      } catch (IOException e) {
        // finish() meets it again
      }
    }

    private final class Body extends FilterOutputStream {
      private boolean closed;

      Body(OutputStream out) {
        super(out);
      }

      @Override
      public void write(int b) throws IOException {
        check();
        out.write(b);
      }

      @Override
      public void write(byte[] bytes, int offset, int length) throws IOException {
        check();
        out.write(bytes, offset, length);
      }

      @Override
      public void flush() throws IOException {
        check();
        out.flush();
      }

      @Override
      public void close() throws IOException {
        if (!closed && began && !complete) {
          out.flush();
        }
        closed = true;
      }

      private void check() throws IOException {
        if (closed) {
          throw new IOException("the answer's body is closed");
        }
      }
    }

    @Override
    public void setStreams(InputStream in, OutputStream out) {
      http.setStreams(in, null);
      if (out != null) {
        body = out;
      }
    }

    @Override
    public Headers getRequestHeaders() {
      return requestHeaders;
    }

    @Override
    public OutputStream getResponseBody() {
      return body;
    }

    @Override
    public Headers getResponseHeaders() {
      return http.getResponseHeaders();
    }

    @Override
    public URI getRequestURI() {
      return http.getRequestURI();
    }

    @Override
    public String getRequestMethod() {
      return http.getRequestMethod();
    }

    @Override
    public HttpContext getHttpContext() {
      return http.getHttpContext();
    }

    @Override
    public InputStream getRequestBody() {
      return http.getRequestBody();
    }

    @Override
    public InetSocketAddress getRemoteAddress() {
      return http.getRemoteAddress();
    }

    @Override
    public int getResponseCode() {
      return http.getResponseCode();
    }

    @Override
    public InetSocketAddress getLocalAddress() {
      return http.getLocalAddress();
    }

    @Override
    public String getProtocol() {
      return http.getProtocol();
    }

    @Override
    public Object getAttribute(String name) {
      return http.getAttribute(name);
    }

    @Override
    public void setAttribute(String name, Object value) {
      http.setAttribute(name, value);
    }

    @Override
    public HttpPrincipal getPrincipal() {
      return http.getPrincipal();
    }
  }

  // Valid JSON that is not read must fail the call: as an empty batch its messages would be lost.
  private static final class TooDeep extends RuntimeException {
    TooDeep() {
      super("the trigger's JSON is nested deeper than " + Json.MAX_DEPTH + " levels, send a flatter message");
    }
  }

  // The JSON of RFC 8259, because the Java runtime has none: objects are
  // LinkedHashMap, arrays ArrayList, whole numbers Long and all others Double.
  private static final class Json {
    private static final int MAX_DEPTH = 500; // each level takes stack

    private final String text;
    private int at;

    private Json(String text) {
      this.text = text;
    }

    // The object in a trigger's body; an empty one when it holds anything else.
    @SuppressWarnings("unchecked")
    static Map<String, Object> object(byte[] body) {
      Json json = new Json(new String(body, StandardCharsets.UTF_8));
      try {
        Object value = json.value(0);
        json.peek();
        if (value instanceof Map<?, ?> map && json.at == json.text.length()) {
          return (Map<String, Object>) map;
        }
      } catch (IllegalArgumentException e) {
        // not JSON
      }
      return Map.of();
    }

    static String quote(String text) {
      StringBuilder out = new StringBuilder("\"");
      for (int i = 0; i < text.length(); i++) {
        char c = text.charAt(i);
        boolean pair = Character.isHighSurrogate(c) && i + 1 < text.length() && Character.isLowSurrogate(text.charAt(i + 1));
        if (pair) {
          out.append(c).append(text.charAt(++i));
        } else if (c == '"' || c == '\\') {
          out.append('\\').append(c);
        } else if (c < ' ' || Character.isSurrogate(c)) { // half a pair has no UTF-8
          out.append(String.format("\\u%04x", (int) c));
        } else {
          out.append(c);
        }
      }
      return out.append('"').toString();
    }

    private Object value(int depth) {
      if (depth > MAX_DEPTH) {
        throw new TooDeep();
      }
      switch (peek()) {
        case '{' -> {
          Map<String, Object> map = new LinkedHashMap<>();
          at++;
          if (!skip('}')) {
            do {
              if (peek() != '"') {
                throw wrong();
              }
              String key = string();
              expect(':');
              map.put(key, value(depth + 1));
            } while (skip(','));
            expect('}');
          }
          return map;
        }
        case '[' -> {
          List<Object> list = new ArrayList<>();
          at++;
          if (!skip(']')) {
            do {
              list.add(value(depth + 1));
            } while (skip(','));
            expect(']');
          }
          return list;
        }
        case '"' -> {
          return string();
        }
        case 't' -> {
          return word("true", true);
        }
        case 'f' -> {
          return word("false", false);
        }
        case 'n' -> {
          return word("null", null);
        }
        default -> {
          return number();
        }
      }
    }

    // The next character after white space, 0 at the end.
    private char peek() {
      while (at < text.length() && " \t\r\n".indexOf(text.charAt(at)) >= 0) {
        at++;
      }
      return at < text.length() ? text.charAt(at) : 0;
    }

    private boolean skip(char c) {
      if (peek() != c) {
        return false;
      }
      at++;
      return true;
    }

    private void expect(char c) {
      if (!skip(c)) {
        throw wrong();
      }
    }

    private Object word(String word, Object value) {
      if (!text.startsWith(word, at)) {
        throw wrong();
      }
      at += word.length();
      return value;
    }

    private String string() {
      StringBuilder out = new StringBuilder();
      for (at++; at < text.length(); at++) {
        char c = text.charAt(at);
        if (c == '"') {
          at++;
          return out.toString();
        }
        if (c < ' ') {
          throw wrong();
        }
        if (c != '\\') {
          out.append(c);
          continue;
        }
        char escape = ++at < text.length() ? text.charAt(at) : 0;
        int plain = "\"\\/bfnrt".indexOf(escape);
        if (escape == 'u') {
          int code = 0;
          for (int i = 0; i < 4; i++) {
            int digit = ++at < text.length() && text.charAt(at) < 128 ? Character.digit(text.charAt(at), 16) : -1;
            if (digit < 0) {
              throw wrong();
            }
            code = code * 16 + digit;
          }
          out.append((char) code);
        } else if (plain >= 0) {
          out.append("\"\\/\b\f\n\r\t".charAt(plain));
        } else {
          throw wrong();
        }
      }
      throw wrong();
    }

    private Object number() {
      int start = at;
      if (at < text.length() && text.charAt(at) == '-') {
        at++;
      }
      int first = at;
      int digits = digits();
      if (digits == 0 || (digits > 1 && text.charAt(first) == '0')) {
        throw wrong();
      }
      boolean whole = true;
      if (at < text.length() && text.charAt(at) == '.') {
        at++;
        whole = false;
        if (digits() == 0) {
          throw wrong();
        }
      }
      if (at < text.length() && (text.charAt(at) == 'e' || text.charAt(at) == 'E')) {
        at++;
        whole = false;
        if (at < text.length() && (text.charAt(at) == '+' || text.charAt(at) == '-')) {
          at++;
        }
        if (digits() == 0) {
          throw wrong();
        }
      }
      String number = text.substring(start, at);
      if (whole) {
        try {
          return Long.valueOf(number);
        } catch (NumberFormatException e) {
          // too large for a Long
        }
      }
      return Double.valueOf(number);
    }

    private int digits() {
      int start = at;
      while (at < text.length() && text.charAt(at) >= '0' && text.charAt(at) <= '9') {
        at++;
      }
      return at - start;
    }

    private IllegalArgumentException wrong() {
      return new IllegalArgumentException("not JSON at character " + at);
    }
  }
}
