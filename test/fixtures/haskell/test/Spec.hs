module Main (main) where

import System.Exit (exitFailure)

import Fixture.Greeter (greet)
import Fixture.Person (Person (..))

main :: IO ()
main =
  if greet (Person "Ada" 36) == "Hello, Ada"
    then putStrLn "ok"
    else exitFailure
