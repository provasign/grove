using System.Text;
using Newtonsoft.Json;

namespace App
{
    public static class Json
    {
        public static T Load<T>(string s) => JsonConvert.DeserializeObject<T>(s);
    }
}
