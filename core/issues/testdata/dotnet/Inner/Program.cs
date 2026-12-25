using System;

class Shop
{
    static void Connect() => throw new InvalidOperationException("pool is closed");

    static void Load()
    {
        try { Connect(); }
        catch (Exception e) { throw new ApplicationException("loading orders failed", e); }
    }

    static void Main() => Load();
}
