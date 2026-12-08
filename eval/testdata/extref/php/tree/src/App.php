<?php

namespace App;

use Monolog\Logger;
use Monolog\Handler\StreamHandler;

class App
{
    public function build(): Logger
    {
        $log = new Logger('app');
        $log->pushHandler(new StreamHandler('php://stderr'));
        return $log;
    }

    public static function level(): int
    {
        return Logger::toMonologLevel('info')->value;
    }
}
