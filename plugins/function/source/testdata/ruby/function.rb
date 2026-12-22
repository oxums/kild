# testdata/README.md in Ruby.
require "json"

TEXT = { "content-type" => "text/plain" }.freeze

def lines(path)
  Enumerator.new do |out|
    out << "one\n"
    sleep(path == "/cut" ? 0.1 : 1)
    raise "cut here" if path == "/cut"

    out << "two\n"
  end
end

HANDLE = lambda do |env|
  path = env["PATH_INFO"]
  puts "called #{path}"
  case path
  when "/headers"
    [201, TEXT.merge("x-one" => "1", "set-cookie" => ["a=1", "b=2"]), ["made"]]
  when "/empty"
    [204, {}, []]
  when "/throw"
    raise "boom"
  when "/stream", "/cut"
    [200, TEXT, lines(path)]
  when "/slow"
    sleep 1
    [200, TEXT, ["done"]]
  else
    [200, { "content-type" => "application/json" }, [JSON.generate({
      method: env["REQUEST_METHOD"], path: path, query: env["QUERY_STRING"],
      body: env["rack.input"].read.to_s.dup.force_encoding("UTF-8"),
      trigger: env["HTTP_X_KILD_TRIGGER"], token: ENV["KILD_TRIGGER_TOKEN"], greeting: ENV["GREETING"]
    })]]
  end
end

SCHEDULED = lambda do |event|
  puts "scheduled #{event["cron"]} #{event["scheduledTime"]}"
  raise "boom" if event["cron"] == "throw"

  event["cron"] != "no-retry"
end

QUEUE = lambda do |batch|
  retried = []
  batch["messages"].each do |message|
    puts "message #{message["id"]} #{message["attempts"]} of #{batch["queue"]}"
    body = message["body"].is_a?(Hash) ? message["body"] : {}
    raise "boom" if body["throw"]

    retried << message["id"] if body["retry"]
  end
  retried
end
