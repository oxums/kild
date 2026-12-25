using System;
using System.Threading.Tasks;

class Shop
{
    static async Task Charge()
    {
        await Task.Delay(5);
        throw new TimeoutException("the bank did not answer");
    }

    static async Task Main()
    {
        try { await Charge(); }
        catch (Exception e) { Console.Error.WriteLine(e); }
    }
}
