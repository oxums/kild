// Kild's .NET function shim (f/source): the user's class behind HTTP on $PORT.
// What it promises is in presets/README.md.
using System.Reflection;
using System.Runtime.CompilerServices;
using System.Security.Cryptography;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Http;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Hosting;
using Microsoft.Extensions.Logging;
using Microsoft.Extensions.Logging.Console;

var token = Environment.GetEnvironmentVariable("KILD_TRIGGER_TOKEN") ?? "";
Environment.SetEnvironmentVariable("KILD_TRIGGER_TOKEN", null); // the handlers never see it
var entry = Environment.GetEnvironmentVariable("KILD_ENTRY") ?? "/app/Function.cs";
var portText = Environment.GetEnvironmentVariable("PORT") ?? "8080";
if (!ushort.TryParse(portText, out var port))
    return Fail($"PORT is \"{portText}\", which is not a port. Set it to a number from 1 to 65535, or remove it for 8080.");

var type = typeof(%CLASS%);
MethodInfo? handle, scheduled, queue;
object? instance = null;
try
{
    handle = Find("Handle", "void or Task Handle(HttpContext context)", result => result == typeof(void), typeof(HttpContext));
    scheduled = Find("Scheduled", "void, Task, bool or Task<bool> Scheduled(T tick)", result => result == typeof(void) || result == typeof(bool));
    queue = Find("Queue", "void, Task, List<string> or Task<List<string>> Queue(T batch)", result => result == typeof(void) || result.IsAssignableTo(typeof(IEnumerable<string>)));
    if (new[] { handle, scheduled, queue }.Any(method => method is { IsStatic: false }))
    {
        if (type.IsAbstract || type.GetConstructor(Type.EmptyTypes) == null)
            throw new Refused($"{type} cannot be created: it is abstract or has no public constructor without parameters. Add one, or make the handlers static.");
        instance = Activator.CreateInstance(type, BindingFlags.Public | BindingFlags.Instance | BindingFlags.DoNotWrapExceptions, null, null, null);
    }
}
catch (Refused e)
{
    return Fail(e.Message);
}
catch (Exception e)
{
    return Fail($"the constructor of {type} failed, so the function cannot start. Fix what it says here:\n{e}");
}

// The empty builder reads no appsettings.json and no ASPNETCORE_ variables: they are the user's.
var builder = WebApplication.CreateEmptyBuilder(new());
builder.WebHost.UseKestrelCore().ConfigureKestrel(kestrel =>
{
    kestrel.Listen(System.Net.IPAddress.Any, port);
    kestrel.AddServerHeader = false;
    kestrel.AllowSynchronousIO = true; // a void Handle reads its body with ReadToEnd
    // Kild's router limits the size and the time of a request.
    kestrel.Limits.MaxRequestBodySize = null;
    kestrel.Limits.MinRequestBodyDataRate = null;
    kestrel.Limits.MinResponseDataRate = null;
});
// The host's own category and Kestrel's repeat the errors that are reported here.
builder.Logging.SetMinimumLevel(LogLevel.Warning).AddFilter("Microsoft.Extensions.Hosting", LogLevel.None).AddFilter("Microsoft.AspNetCore.Server.Kestrel", LogLevel.None).AddSimpleConsole(console =>
{
    console.SingleLine = true;
    console.ColorBehavior = LoggerColorBehavior.Disabled;
});
builder.Services.Configure<HostOptions>(host => host.ShutdownTimeout = TimeSpan.FromSeconds(10));
var app = builder.Build();
app.Run(Answer);
try
{
    await app.StartAsync();
}
catch (IOException e)
{
    return Fail($"port {port} cannot be opened: {e.Message} If the function's own code listens on it, use another port there.");
}
Console.WriteLine($"kild: {entry} listening on :{port}");
try
{
    await app.WaitForShutdownAsync(); // ends on SIGTERM
}
catch (Exception e) when (e is OperationCanceledException or AggregateException)
{
    // Calls were still in progress after the 10 seconds.
}
Environment.Exit(0); // without waiting for threads that the handlers left behind
return 0;

static int Fail(string message)
{
    Console.Error.WriteLine($"kild: {message}");
    Environment.Exit(1); // now, whatever threads the constructor started
    return 1;
}

// Finds a handler and refuses, at the start, one that could not be called the right way.
MethodInfo? Find(string name, string shape, Func<Type, bool> returns, Type? takes = null)
{
    var methods = type.GetMember(name, MemberTypes.Method, BindingFlags.Public | BindingFlags.Instance | BindingFlags.Static | BindingFlags.FlattenHierarchy);
    if (methods.Length == 0)
        return null;
    var method = (MethodInfo)methods[0];
    var result = method.ReturnType;
    if (result == typeof(void) && method.IsDefined(typeof(AsyncStateMachineAttribute)))
        throw new Refused($"{type}.{name} is async void, so nobody can wait for it and an exception in it ends the process. Make it async Task.");
    if (result == typeof(Task) || result == typeof(ValueTask))
        result = typeof(void);
    else if (result.IsGenericType && (result.GetGenericTypeDefinition() == typeof(Task<>) || result.GetGenericTypeDefinition() == typeof(ValueTask<>)))
        result = result.GetGenericArguments()[0];
    var parameters = method.GetParameters();
    if (methods.Length > 1 || method.IsGenericMethod || parameters.Length != 1 || !returns(result) || (takes != null && parameters[0].ParameterType != takes))
        throw new Refused($"{type}.{name} cannot be called: Kild needs one public method of the shape {shape}. Change it, or give a method that is not a handler another name.");
    return method;
}

// Calls a handler and waits for it. What it returned comes back, null for a void one.
async Task<object?> Call(MethodInfo method, object? argument)
{
    var result = method.Invoke(instance, BindingFlags.DoNotWrapExceptions, null, [argument], null);
    // A ValueTask, of anything, becomes a Task.
    var task = result as Task ?? result?.GetType().GetMethod("AsTask")?.Invoke(result, null) as Task;
    if (task == null)
        return result;
    await task;
    return task.GetType().GetProperty("Result")?.GetValue(task);
}

async Task Answer(HttpContext context)
{
    var (request, response) = (context.Request, context.Response);
    // Without the right token these are someone else's: the handler never sees them.
    var kind = request.Headers["x-kild-trigger"].ToString();
    var trusted = token != "" && CryptographicOperations.FixedTimeEquals(Encoding.UTF8.GetBytes(request.Headers["x-kild-trigger-token"].ToString()), Encoding.UTF8.GetBytes(token));
    request.Headers.Remove("x-kild-trigger");
    request.Headers.Remove("x-kild-trigger-token");
    try
    {
        if (trusted && kind != "")
            await Trigger(kind, context);
        else if (handle != null)
            await Call(handle, context);
        else
            await Problem(response, 501, "No fetch handler", $"{type} has no public Handle, so it cannot answer HTTP. Add one: public Task Handle(HttpContext context) => context.Response.WriteAsync(\"hi\");");
    }
    catch (Exception e) when (e is OperationCanceledException or IOException && context.RequestAborted.IsCancellationRequested)
    {
        // The client left, and this is how the handler learned it.
    }
    catch (Exception e)
    {
        Console.Error.WriteLine(e);
        if (response.HasStarted || response.BodyWriter.UnflushedBytes > 0)
        {
            // What was written goes out first: a client may send a request again whose connection closed without a byte.
            try { await response.BodyWriter.FlushAsync(); } catch (Exception) { /* the client left */ }
            throw; // Kestrel sends that and closes, and the client sees the cut; context.Abort() can drop it
        }
        response.Clear();
        await Problem(response, 500, "The function threw", $"{e.GetType().Name}: {e.Message.TrimEnd('.')}. The stack trace is in the function's logs.");
    }
}

async Task Trigger(string kind, HttpContext context)
{
    var response = context.Response;
    switch (kind)
    {
        case "schedule" when scheduled != null:
            var tick = await ReadEvent(context.Request);
            tick["cron"] ??= "";
            tick["scheduledTime"] ??= Now();
            var again = await Call(scheduled, Fit(tick, scheduled)) is not false;
            response.StatusCode = 204;
            response.Headers["x-kild-retry"] = again ? "true" : "false";
            break;
        case "queue" when queue != null:
            var batch = await ReadEvent(context.Request);
            batch["queue"] ??= "";
            batch["messages"] ??= new JsonArray();
            foreach (var message in (batch["messages"] as JsonArray ?? []).OfType<JsonObject>())
            {
                message["attempts"] ??= 1;
                message["timestamp"] ??= Now();
            }
            var retry = (await Call(queue, Fit(batch, queue)) as IEnumerable<string>)?.ToList() ?? [];
            await response.WriteAsJsonAsync(new { retry }, JsonSerializerOptions.Web, "application/json");
            break;
        case "schedule":
            await Problem(response, 501, "No scheduled handler", $"This function has a schedule but {type} has no public Scheduled. Add one, or remove the schedule: public void Scheduled(JsonElement tick) => Console.WriteLine(tick);");
            break;
        case "queue":
            await Problem(response, 501, "No queue handler", $"This function consumes a queue but {type} has no public Queue. Add one, or remove the queue trigger: public void Queue(JsonElement batch) => Console.WriteLine(batch);");
            break;
        default:
            await Problem(response, 400, "Unknown trigger", $"x-kild-trigger {kind} is not one of schedule, queue.");
            break;
    }
}

static long Now() => DateTimeOffset.UtcNow.ToUnixTimeMilliseconds();

static async Task<JsonObject> ReadEvent(HttpRequest request)
{
    try
    {
        // JSON that is only nested deep must not become {}: that would lose the messages.
        return await JsonNode.ParseAsync(request.Body, null, new() { MaxDepth = int.MaxValue }) as JsonObject ?? [];
    }
    catch (JsonException)
    {
        return [];
    }
}

static object? Fit(JsonObject what, MethodInfo handler)
{
    var wanted = handler.GetParameters()[0].ParameterType;
    try
    {
        return what.Deserialize(wanted, JsonSerializerOptions.Web);
    }
    catch (JsonException e)
    {
        throw new JsonException($"{handler.Name} was not called: what arrived does not fit its parameter, {wanted}: {e.Message}", e);
    }
}

static Task Problem(HttpResponse response, int status, string title, string detail)
{
    response.StatusCode = status;
    return response.WriteAsJsonAsync(new { title, detail }, JsonSerializerOptions.Web, "application/problem+json");
}

class Refused(string message) : Exception(message);
