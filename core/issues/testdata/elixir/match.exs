defmodule Shop.Order do
  def load(id) do
    {:ok, order} = fetch(id)
    order
  end

  def fetch(_), do: Process.get(:x, {:error, :not_found})
end

Shop.Order.load(7)
