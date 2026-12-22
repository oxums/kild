// A Kild function. Handle answers HTTP (Triggers → HTTP shows its URL),
// Scheduled runs on its schedules, Queue gets batches from its queues.
// Variables you set on the function arrive in the environment (Environment.GetEnvironmentVariable).
using System.Text.Json;
using Microsoft.AspNetCore.Http;

public record Tick(string Cron, long ScheduledTime);
public record Batch(string Queue, List<Message> Messages);
public record Message(string Id, JsonElement Body);

public class Function
{
    public async Task Handle(HttpContext context)
    {
        var name = context.Request.Query["name"].FirstOrDefault() ?? "world";
        Console.WriteLine($"Hello {name} from {context.Request.Path}");
        await context.Response.WriteAsJsonAsync(new { message = $"Hello, {name}!", at = DateTime.UtcNow });
    }

    public void Scheduled(Tick tick)
    {
        Console.WriteLine($"Scheduled run ({tick.Cron})");
    }

    // Returns the ids of the messages to deliver again later.
    public List<string> Queue(Batch batch)
    {
        foreach (var message in batch.Messages)
            Console.WriteLine($"{batch.Queue}: {message.Body}");
        return [];
    }
}
