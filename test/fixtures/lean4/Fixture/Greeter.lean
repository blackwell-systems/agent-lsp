import Fixture.Person

/-- Greets a person by name. -/
def greet (p : Person) : String :=
  "Hello, " ++ p.name

def greetAll (people : List Person) : List String :=
  people.map greet

class Greeter (α : Type) where
  hello : α → String

instance : Greeter Person where
  hello := greet
