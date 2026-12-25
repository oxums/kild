class OrderError < StandardError; end

def fetch
  {}.fetch(:id)
end

def load
  fetch
rescue KeyError
  raise OrderError, "loading the order failed"
end

load
