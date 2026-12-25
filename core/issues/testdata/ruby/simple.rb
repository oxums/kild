def total(items)
  items.sum { |i| i[:price] / i[:count] }
end

def checkout
  total([{ price: 10, count: 0 }])
end

checkout
