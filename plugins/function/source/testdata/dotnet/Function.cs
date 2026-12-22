// The fixture of testdata/README.md in C#. It has no .csproj: Kild adds one.
using System.Text.Json;
using Microsoft.AspNetCore.Http;

namespace Kild.Fixture;

public record Tick(string Cron, long ScheduledTime);
public record Batch(string Queue, List<Message> Messages);
public record Message(string Id, JsonElement Body, int Attempts);

public class Function
{
    public async Task Handle(HttpContext context)
    {
        var (request, response) = (context.Request, context.Response);
        Console.WriteLine($"called {request.Path}");
        response.ContentType = "text/plain";
        switch (request.Path)
        {
            case "/headers":
                response.StatusCode = 201;
                response.Headers["x-one"] = "1";
                response.Headers.Append("set-cookie", "a=1");
                response.Headers.Append("set-cookie", "b=2");
                await response.WriteAsync("made");
                break;
            case "/empty":
                response.ContentType = null;
                response.StatusCode = 204;
                break;
            case "/throw":
                throw new InvalidOperationException("boom");
            case "/stream":
                await response.WriteAsync("one\n");
                await response.Body.FlushAsync();
                await Task.Delay(1000, context.RequestAborted);
                await response.WriteAsync("two\n");
                break;
            case "/cut":
                await response.WriteAsync("one\n");
                await response.Body.FlushAsync();
                await Task.Delay(100);
                throw new InvalidOperationException("cut here");
            case "/early":
                "one\n"u8.CopyTo(response.BodyWriter.GetSpan(4));
                response.BodyWriter.Advance(4);
                throw new InvalidOperationException("too early");
            case "/slow":
                await Task.Delay(1000);
                await response.WriteAsync("done");
                break;
            default:
                await response.WriteAsJsonAsync(new
                {
                    method = request.Method,
                    path = request.Path.Value,
                    query = request.QueryString.Value?.TrimStart('?'),
                    body = await new StreamReader(request.Body).ReadToEndAsync(),
                    trigger = (string?)request.Headers["x-kild-trigger"],
                    token = Environment.GetEnvironmentVariable("KILD_TRIGGER_TOKEN"),
                    greeting = Environment.GetEnvironmentVariable("GREETING"),
                });
                break;
        }
    }

    public static bool Scheduled(Tick tick)
    {
        Console.WriteLine($"scheduled {tick.Cron} {tick.ScheduledTime}");
        if (tick.Cron == "throw")
            throw new InvalidOperationException("boom");
        return tick.Cron != "no-retry";
    }

    public async Task<List<string>> Queue(Batch batch)
    {
        await Task.Yield();
        var retry = new List<string>();
        foreach (var message in batch.Messages)
        {
            Console.WriteLine($"message {message.Id} {message.Attempts} of {batch.Queue}");
            if (Asks(message, "throw"))
                throw new InvalidOperationException("boom");
            if (Asks(message, "retry"))
                retry.Add(message.Id);
        }
        return retry;
    }

    static bool Asks(Message message, string what) =>
        message.Body.ValueKind == JsonValueKind.Object && message.Body.TryGetProperty(what, out var value) && value.ValueKind == JsonValueKind.True;
}
