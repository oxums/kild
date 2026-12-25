defmodule Shop.PaymentError do
  defexception [:message]
end

defmodule Shop.Pay do
  def charge, do: raise(Shop.PaymentError, "card declined")
end

Shop.Pay.charge()
