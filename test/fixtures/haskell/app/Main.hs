module Main (main) where

import Fixture.Greeter (greet)
import Fixture.Person (Person (..), birthday)

main :: IO ()
main = do
  let ada = Person { name = "Ada", age = 36 }
  putStrLn (greet ada)
  putStrLn (greet (birthday ada))
