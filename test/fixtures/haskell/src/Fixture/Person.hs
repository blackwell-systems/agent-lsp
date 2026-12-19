module Fixture.Person
  ( Person (..)
  , birthday
  ) where

-- | A person with a name and an age.
data Person = Person
  { name :: String
  , age  :: Int
  } deriving (Show)

-- | The next birthday adds one year.
birthday :: Person -> Person
birthday p = p { age = age p + 1 }
