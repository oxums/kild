defmodule Shop do
  def total(items), do: Enum.reduce(items, 0, fn i, a -> a + div(10, i) end)
end

Shop.total([1, 0])
