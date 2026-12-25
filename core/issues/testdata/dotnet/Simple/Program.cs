class Shop
{
    static int Total(int[] counts) => 10 / counts[0];

    static void Main()
    {
        System.Console.WriteLine(Total(new[] { 0 }));
    }
}
