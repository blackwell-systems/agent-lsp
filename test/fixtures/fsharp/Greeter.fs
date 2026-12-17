module Greeter

open Person

let greetAll (people: Person list) = people |> List.map greet
