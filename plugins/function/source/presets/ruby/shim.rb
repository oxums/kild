# frozen_string_literal: true

# Kild's Ruby function shim (f/source). It serves the user's file (KILD_ENTRY)
# over HTTP on $PORT with Puma: HANDLE, a Rack app, answers HTTP, SCHEDULED runs
# on schedules, QUEUE gets batches. ../README.md is the protocol.

require "bundler/setup" # before any other library, so that the user's versions count
require "digest"
require "json"
require "puma"
require "puma/server"

module KildShim
  STOP_TIMEOUT = 10 # seconds for the calls in progress
  MAX_NESTING = 500 # of a trigger's JSON
  token = ENV.delete("KILD_TRIGGER_TOKEN").to_s # the handlers never see it
  # Hashes, so that comparing takes as long for a wrong guess as for a nearly right one.
  TOKEN_HASH = token.empty? ? nil : Digest::SHA256.digest(token)

  # What a handler returned cannot be sent.
  class InvalidResponse < TypeError; end

  # A body Puma asks for its parts, one by one. Puma would write an error page
  # into an answer that is half out, and hand a streaming body the bare socket,
  # without chunks. Here a failure closes the connection, so the client sees the cut.
  class Body
    def initialize(body, env, length)
      @body, @input, @length = body, env["rack.input"], length
      @headers_first = !length.nil? || env["SERVER_PROTOCOL"] == "HTTP/1.0"
    end

    def each
      sent = 0
      send = lambda do |part|
        part = part.to_s
        next if part.empty?

        sent += part.bytesize
        raise InvalidResponse, "the body is longer than its content-length of #{@length}" if @length && sent > @length

        yield part
      end
      @body.respond_to?(:each) ? @body.each(&send) : @body.call(Stream.new(@input, send))
      raise InvalidResponse, "the body has #{sent} bytes, its content-length says #{@length}" if @length && sent < @length
    rescue Puma::ConnectionError
      raise # the client left
    rescue Exception => e
      # Puma sends the headers with the first chunk, so there may still be time for a 500: it asks FAILED for one.
      raise if sent.zero? && !@headers_first && e.is_a?(StandardError)

      KildShim.log(e)
      raise Puma::ConnectionError, "the answer was cut"
    end

    def close
      @body.close if @body.respond_to?(:close)
    rescue StandardError => e
      KildShim.log(e) # the answer is out
    end
  end

  # What a streaming body (Rack 3: it has call, not each) writes to.
  # shortcut: the answer ends when call returns, also when another thread still holds the stream.
  class Stream
    def initialize(input, send)
      @input, @send, @closed = input, send, false
    end

    def write(*parts)
      raise IOError, "the stream is closed" if @closed

      parts.sum { |part| @send.call(part); part.to_s.bytesize }
    end

    def <<(part)
      write(part)
      self
    end

    def read(...) = @input.read(...)
    def flush = self
    def close = close_write
    def close_read = nil
    def closed? = @closed

    def close_write
      @closed = true
      nil
    end
  end

  # Puma asks it when an answer cannot be sent (500), and for its own refusals of a request (400 and others).
  FAILED = lambda do |error, _env, status|
    next [status, {}, []] unless status == 500

    KildShim.log(error)
    KildShim.threw(error)
  end

  module_function

  def call(env)
    kind = env.delete("HTTP_X_KILD_TRIGGER").to_s
    token = env.delete("HTTP_X_KILD_TRIGGER_TOKEN").to_s
    return trigger(kind, env) if !kind.empty? && TOKEN_HASH && Digest::SHA256.digest(token) == TOKEN_HASH

    handler = find(:HANDLE)
    if handler.nil?
      return problem(501, "No fetch handler", "This function defines no HANDLE, so it cannot answer HTTP. " \
        'Add one: HANDLE = ->(env) { [200, {"content-type" => "text/plain"}, ["hi"]] }.')
    end
    respond(handler.call(env), env)
  rescue Exception => e # an endless recursion or a call of exit is no StandardError
    log(e)
    threw(e)
  end

  # A Rack response as Puma can send it safely.
  def respond(response, env)
    unless response.respond_to?(:to_ary) && response.to_ary.size == 3
      raise InvalidResponse, "HANDLE returned #{response.class}, not [status, headers, body]"
    end

    status, headers, body = response.to_ary
    # Puma frames the answer; a framing of the function's own would contradict it.
    headers = headers.to_h { |name, value| [name.to_s.downcase, value] }.except("transfer-encoding")
    body = [body] if body.is_a?(String)
    if body.nil? || body.respond_to?(:to_ary)
      parts = body.to_a.compact
      raise InvalidResponse, "the body has a part that is no String" unless parts.all?(String)

      headers.delete("content-length") unless env["REQUEST_METHOD"] == "HEAD" # Puma counts
      [status, headers, parts]
    elsif body.respond_to?(:to_path)
      headers.delete("content-length")
      [status, headers, body]
    elsif body.respond_to?(:each) || body.respond_to?(:call)
      [status, headers, Body.new(body, env, headers["content-length"]&.to_i)]
    else
      raise InvalidResponse, "the body is a #{body.class}: it needs each or call, for example an array of strings"
    end
  end

  def trigger(kind, env)
    case kind
    when "schedule"
      handler = find(:SCHEDULED)
      if handler.nil?
        return problem(501, "No scheduled handler", "This function has a schedule but defines no SCHEDULED. " \
          "Add one: SCHEDULED = ->(event) { ... }, or remove the schedule.")
      end
      body = parse(env)
      event = { "cron" => body["cron"].to_s, "scheduledTime" => number(body["scheduledTime"], now) }
      retried = handler.call(event) != false
      [204, { "x-kild-retry" => retried.to_s }, []]
    when "queue"
      handler = find(:QUEUE)
      if handler.nil?
        return problem(501, "No queue handler", "This function consumes a queue but defines no QUEUE. " \
          "Add one: QUEUE = ->(batch) { ... }, or remove the queue trigger.")
      end
      body = parse(env)
      messages = Array(body["messages"]).grep(Hash).map do |message|
        { "id" => message["id"].to_s, "body" => message["body"],
          "attempts" => number(message["attempts"], 1), "timestamp" => number(message["timestamp"], now) }
      end
      retried = handler.call({ "queue" => body["queue"].to_s, "messages" => messages })
      # Only an array of ids counts: messages.each returns the messages.
      retried = retried.is_a?(Array) ? retried.grep(String).uniq : []
      [200, { "content-type" => "application/json" }, [JSON.generate({ "retry" => retried })]]
    else
      problem(400, "Unknown trigger", "x-kild-trigger #{kind} is not one of schedule, queue.")
    end
  end

  # The JSON object of a trigger; an empty one when it is anything else. JSON
  # nested too deep fails the call: as an empty batch its messages would be lost.
  def parse(env)
    body = JSON.parse(env["rack.input"].read.to_s.dup.force_encoding(Encoding::UTF_8), max_nesting: MAX_NESTING)
    body.is_a?(Hash) ? body : {}
  rescue JSON::NestingError
    raise JSON::NestingError, "the trigger's JSON is nested deeper than #{MAX_NESTING} levels, send a flatter message"
  rescue JSON::ParserError
    {}
  end

  def find(name)
    Object.const_get(name) if Object.const_defined?(name)
  end

  def number(value, missing) = value.is_a?(Numeric) ? value.to_i : missing

  def now = Process.clock_gettime(Process::CLOCK_REALTIME, :millisecond)

  def threw(error)
    problem(500, "The function threw", "#{error.class}: #{error.message}. The stack trace is in the function's logs.")
  end

  def problem(status, title, detail)
    detail = detail.dup.force_encoding(Encoding::UTF_8).scrub
    [status, { "content-type" => "application/problem+json" }, [JSON.generate({ "title" => title, "detail" => detail })]]
  end

  def log(error)
    $stderr.puts error.full_message(highlight: false)
  end

  def start
    $stdout.sync = $stderr.sync = true
    ENV["RACK_ENV"] ||= "production"
    entry = ENV.fetch("KILD_ENTRY", "/app/function.rb")
    require entry
    %i[HANDLE SCHEDULED QUEUE].each do |name|
      next if find(name).nil? || find(name).respond_to?(:call)

      abort "kild: #{name} in #{entry} has no call method. Make it a lambda, like #{name} = ->(argument) { ... }."
    end

    port = Integer(ENV.fetch("PORT", "8080"))
    # Calls at the same time. Threads share one processor core, so this many are for calls that wait.
    threads = Integer(ENV.fetch("RUBY_THREADS", "16"))
    server = Puma::Server.new(method(:call), nil, {
      min_threads: 1, max_threads: threads, environment: "production",
      supported_http_methods: :any, lowlevel_error_handler: FAILED,
      persistent_timeout: 86_400 # the router closes idle connections: closed here, one could just be taking the next call
    })
    server.add_tcp_listener("0.0.0.0", port)
    running = server.run
    stopping = false
    # After the function's file, which may have set its own. Not Puma's launcher: it exits with 143.
    %w[TERM INT].each do |signal|
      trap(signal) do
        stopping = true
        Thread.new { sleep STOP_TIMEOUT; exit!(0) }
        server.stop
      end
    end
    puts "kild: #{entry} listening on :#{port}"
    running.join
    exit(stopping ? 0 : 1)
  end
end

KildShim.start
