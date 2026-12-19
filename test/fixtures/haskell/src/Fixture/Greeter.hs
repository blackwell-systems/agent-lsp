module Fixture.Greeter
  ( Greeter (..)
  , greet
  , greetAll
  ) where

import Fixture.Person (Person (..))

-- | Anything that can say hello.
class Greeter a where
  hello :: a -> String

instance Greeter Person where
  hello = greet

-- | Greets a person by name.
greet :: Person -> String
greet p = "Hello, " ++ name p

greetAll :: [Person] -> [String]
greetAll people = map greet people
