require "logger"

def charge = raise(ArgumentError, "card declined")

log = Logger.new($stderr)
begin
  charge
rescue => e
  log.error(e)
end
