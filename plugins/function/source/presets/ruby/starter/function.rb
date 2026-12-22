# A Kild function. HANDLE answers HTTP (Triggers -> HTTP shows its URL) and is a
# Rack app, SCHEDULED runs on its schedules, QUEUE gets batches from its queues.
# Variables you set on the function arrive in ENV. For gems, add a Gemfile.
require "json"
require "time"
require "uri"

HANDLE = lambda do |env|
  name = URI.decode_www_form(env["QUERY_STRING"]).to_h.fetch("name", "world")
  puts "Hello #{name} from #{env["PATH_INFO"]}"
  [200, { "content-type" => "application/json" }, [JSON.generate({ message: "Hello, #{name}!", at: Time.now.utc.iso8601 })]]
end

SCHEDULED = lambda do |event|
  puts "Scheduled run (#{event["cron"]})"
end

QUEUE = lambda do |batch|
  batch["messages"].each do |message|
    puts "#{batch["queue"]}: #{JSON.generate(message["body"])}"
  end
  [] # the ids of messages to deliver again later
end
