using System;
using Newtonsoft.Json;
using Serilog;

namespace App
{
    public static class Program
    {
        public static string Save(object o) => JsonConvert.SerializeObject(o);

        public static void Main()
        {
            Log.Information("saving");
            Console.WriteLine(Save(1));
        }
    }
}
